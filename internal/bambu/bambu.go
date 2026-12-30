// Package bambu drives a Bambu Lab printer on the local network (LAN-only
// mode with Developer Mode on): status and commands over the printer's MQTT
// broker (TLS, port 8883), files over implicit FTPS (port 990). The user
// name is "bblp" and the password is the printer's access code.
//
// Layer gating: before upload, a pause (M400 U1) is put after every paid
// layer except the last, with the nozzle lifted off the part. The printer
// stops at the end of each layer; the agent resumes it only when the next
// layer is paid. So the whole file is on the printer, but no layer starts
// before it is paid.
package bambu

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/md5" //nolint:gosec // the printer's file check, not security
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Start methods.
const (
	StartProject = "project" // upload a .gcode.3mf, start with project_file (what Bambu Studio does)
	StartGCode   = "gcode"   // upload a .gcode, start with gcode_file
)

// Printer is one Bambu Lab printer.
type Printer struct {
	Host       string // printer IP on the LAN
	Serial     string // printer serial number (Settings > Device on the printer)
	AccessCode string // LAN access code (Settings > LAN only on the printer)
	Model      string // for display, e.g. "H2S"

	// StartMethod is StartProject (default) or StartGCode.
	StartMethod string
	// ProjectURL is where project_file finds the upload; %s is the file
	// name. Default "file:///sdcard/%s".
	ProjectURL string
	// GCodePath is the gcode_file parameter; %s is the file name.
	// Default "/sdcard/%s".
	GCodePath string
	// AMSSlot: 0 prints from the external spool, 1-16 from that AMS slot.
	AMSSlot int
	// LiftMM lifts the nozzle off the part during a layer pause; 0 means 1.
	LiftMM float64

	// For tests: addresses instead of Host:8883 and Host:990.
	MQTTAddr, FTPAddr string
	// Log receives notes for the operator.
	Log func(format string, args ...any)

	mu      sync.Mutex
	conn    *mqttConn
	st      map[string]any // merged "print" report
	changed chan struct{}
	seq     int
	lastErr string
	running bool

	job     string
	file    string
	gcode   []byte
	md5     string
	layers  int
	started bool
	printed int
}

// Name describes the printer.
func (p *Printer) Name() string {
	m := p.Model
	if m == "" {
		m = "printer"
	}
	return fmt.Sprintf("Bambu Lab %s at %s", m, p.Host)
}

func (p *Printer) logf(format string, args ...any) {
	if p.Log != nil {
		p.Log(format, args...)
	}
}

func (p *Printer) mqttAddr() string {
	if p.MQTTAddr != "" {
		return p.MQTTAddr
	}
	return p.Host + ":8883"
}

func (p *Printer) ftpAddr() string {
	if p.FTPAddr != "" {
		return p.FTPAddr
	}
	return p.Host + ":990"
}

// Connect starts keeping a connection to the printer (reconnecting when it
// drops) until ctx is done.
func (p *Printer) Connect(ctx context.Context) {
	p.mu.Lock()
	if p.running {
		p.mu.Unlock()
		return
	}
	p.running = true
	if p.changed == nil {
		p.changed = make(chan struct{})
	}
	p.mu.Unlock()
	go func() {
		backoff := time.Second
		for ctx.Err() == nil {
			err := p.session(ctx)
			p.mu.Lock()
			p.conn = nil
			if err != nil {
				p.lastErr = err.Error()
			}
			p.notifyLocked()
			p.mu.Unlock()
			if err != nil && ctx.Err() == nil {
				p.logf("printer connection: %v (retrying)", err)
			}
			select {
			case <-ctx.Done():
				return
			case <-time.After(backoff):
			}
			backoff = min(backoff*2, 20*time.Second)
		}
	}()
}

// Check connects once and returns the printer's state, for the setup
// screen's "Test connection".
func (p *Printer) Check(ctx context.Context) (string, error) {
	cctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	c, err := dialMQTT(cctx, p.mqttAddr(), "bblp", p.AccessCode, "payprint-check-"+strconv.FormatInt(time.Now().UnixNano()%1e6, 10))
	if err != nil {
		return "", err
	}
	defer c.close(nil)
	got := make(chan map[string]any, 1)
	var (
		mu      sync.Mutex
		subCode = -1
		msgs    int
	)
	c.onSubAck = func(code byte) { mu.Lock(); subCode = int(code); mu.Unlock() }
	go func() {
		_ = c.loop(func(_ string, payload []byte) {
			mu.Lock()
			msgs++
			mu.Unlock()
			var m struct {
				Print map[string]any `json:"print"`
			}
			if json.Unmarshal(payload, &m) == nil && m.Print["gcode_state"] != nil {
				select {
				case got <- m.Print:
				default:
				}
			}
		})
	}()
	if err := c.subscribe("device/" + p.Serial + "/report"); err != nil {
		return "", err
	}
	if err := c.publish("device/"+p.Serial+"/request", pushAll()); err != nil {
		return "", err
	}
	select {
	case m := <-got:
		if err := ftpCheck(cctx, p); err != nil {
			return "", fmt.Errorf("MQTT works, but file upload does not: %w", err)
		}
		return fmt.Sprintf("connected: state %v, nozzle %v°C, bed %v°C; file upload works", m["gcode_state"], m["nozzle_temper"], m["bed_temper"]), nil
	case <-cctx.Done():
		mu.Lock()
		defer mu.Unlock()
		switch {
		case subCode == 0x80:
			return "", errors.New("connected, but the printer refused the status topic: the serial number does not match this printer")
		case msgs > 0:
			return "", fmt.Errorf("connected, the printer sent %d messages but none with a print status (unexpected firmware format)", msgs)
		case subCode == -1:
			return "", errors.New("connected, but the printer did not answer the subscription: check that LAN-only and Developer Mode are on")
		}
		return "", errors.New("connected, but the printer sent no status: check the serial number, and that LAN-only and Developer Mode are on")
	}
}

func ftpCheck(ctx context.Context, p *Printer) error {
	return upload(ctx, p.ftpAddr(), "bblp", p.AccessCode, "payprint-check.txt", []byte("PayPrint connection test\n"))
}

func pushAll() []byte {
	b, _ := json.Marshal(map[string]any{"pushing": map[string]any{"sequence_id": "0", "command": "pushall", "version": 1, "push_target": 1}})
	return b
}

func (p *Printer) session(ctx context.Context) error {
	dctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	c, err := dialMQTT(dctx, p.mqttAddr(), "bblp", p.AccessCode, "payprint-agent-"+strconv.FormatInt(time.Now().UnixNano()%1e6, 10))
	cancel()
	if err != nil {
		return err
	}
	stop := context.AfterFunc(ctx, func() { c.close(ctx.Err()) })
	defer stop()
	if err := c.subscribe("device/" + p.Serial + "/report"); err != nil {
		c.close(err)
		return err
	}
	if err := c.publish("device/"+p.Serial+"/request", pushAll()); err != nil {
		c.close(err)
		return err
	}
	p.mu.Lock()
	p.conn, p.lastErr = c, ""
	p.mu.Unlock()
	p.logf("connected to the printer at %s", p.Host)
	err = c.loop(p.onReport)
	if ctx.Err() != nil {
		return nil
	}
	return err
}

// onReport merges a status report.
func (p *Printer) onReport(_ string, payload []byte) {
	var m struct {
		Print map[string]any `json:"print"`
	}
	if json.Unmarshal(payload, &m) != nil || m.Print == nil {
		return
	}
	if cmd, _ := m.Print["command"].(string); cmd != "" && cmd != "push_status" {
		// A reply to one of our commands.
		if r, _ := m.Print["result"].(string); strings.EqualFold(r, "fail") {
			p.logf("printer refused %q: %v", cmd, m.Print["reason"])
		}
		return
	}
	p.mu.Lock()
	if p.st == nil {
		p.st = map[string]any{}
	}
	for k, v := range m.Print {
		p.st[k] = v
	}
	p.notifyLocked()
	p.mu.Unlock()
}

func (p *Printer) notifyLocked() {
	if p.changed != nil {
		close(p.changed)
	}
	p.changed = make(chan struct{})
}

func (p *Printer) stateLocked() (state string, layer, total int, perr int64) {
	state, _ = p.st["gcode_state"].(string)
	layer = num(p.st["layer_num"])
	total = num(p.st["total_layer_num"])
	perr = int64(num(p.st["print_error"]))
	return
}

func num(v any) int {
	switch x := v.(type) {
	case float64:
		return int(x)
	case string:
		n, _ := strconv.Atoi(x)
		return n
	}
	return 0
}

// Status reports the printer state for the operator and the customer.
func (p *Printer) Status() (string, string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.conn == nil {
		d := "not connected"
		if p.lastErr != "" {
			d = p.lastErr
		}
		return "offline", d
	}
	state, layer, total, perr := p.stateLocked()
	d := fmt.Sprintf("%s, printer layer %d/%d", strings.ToLower(state), layer, total)
	if t := num(p.st["nozzle_temper"]); t > 0 {
		d += fmt.Sprintf(", nozzle %d°C, bed %d°C", t, num(p.st["bed_temper"]))
	}
	if perr != 0 {
		d += fmt.Sprintf(", error %08X (see the printer screen)", perr)
	}
	if p.job != "" {
		d += fmt.Sprintf("; PayPrint layers %d/%d", p.printed, p.layers)
	}
	word := map[string]string{"RUNNING": "printing", "PREPARE": "preparing", "PAUSE": "paused", "FINISH": "idle", "FAILED": "error", "IDLE": "idle"}[state]
	if word == "" {
		word = strings.ToLower(state)
	}
	return word, d
}

func (p *Printer) send(cmd map[string]any) error {
	p.mu.Lock()
	c := p.conn
	p.seq++
	cmd["sequence_id"] = strconv.Itoa(p.seq)
	p.mu.Unlock()
	if c == nil {
		return errors.New("printer not connected")
	}
	b, _ := json.Marshal(map[string]any{"print": cmd})
	return c.publish("device/"+p.Serial+"/request", b)
}

// Load inserts the layer pauses, uploads the file and remembers the job.
// It does not start printing.
func (p *Printer) Load(ctx context.Context, jobID string, gcode []byte, ends []int64) error {
	g, err := WithPauses(gcode, ends, p.LiftMM)
	if err != nil {
		return err
	}
	id := jobID
	if len(id) > 8 {
		id = id[:8]
	}
	name, data := "payprint-"+id+".gcode", g
	sum := md5.Sum(g) //nolint:gosec // file check
	if p.StartMethod != StartGCode {
		name += ".3mf"
		data, err = Make3MF(g)
		if err != nil {
			return err
		}
	}
	uctx, cancel := context.WithTimeout(ctx, 10*time.Minute)
	defer cancel()
	p.logf("uploading %s (%d KB) to the printer", name, len(data)/1024)
	if err := upload(uctx, p.ftpAddr(), "bblp", p.AccessCode, name, data); err != nil {
		return err
	}
	p.mu.Lock()
	p.job, p.file, p.gcode, p.md5, p.layers = jobID, name, nil, strings.ToUpper(hex.EncodeToString(sum[:])), len(ends)
	p.started, p.printed = false, 0
	p.mu.Unlock()
	return nil
}

func (p *Printer) startCmd() map[string]any {
	if p.StartMethod == StartGCode {
		path := p.GCodePath
		if path == "" {
			path = "/sdcard/%s"
		}
		return map[string]any{"command": "gcode_file", "param": fmt.Sprintf(path, p.file)}
	}
	url := p.ProjectURL
	if url == "" {
		url = "file:///sdcard/%s"
	}
	mapping := []int{}
	if p.AMSSlot > 0 {
		mapping = []int{p.AMSSlot - 1}
	}
	return map[string]any{
		"command": "project_file", "param": "Metadata/plate_1.gcode", "url": fmt.Sprintf(url, p.file), "md5": p.md5,
		"project_id": "0", "profile_id": "0", "task_id": "0", "subtask_id": "0", "subtask_name": "PayPrint " + p.file,
		"file": "", "timelapse": false, "bed_type": "auto", "bed_levelling": true, "flow_cali": false,
		"vibration_cali": false, "layer_inspect": false, "use_ams": p.AMSSlot > 0, "ams_mapping": mapping,
	}
}

// PrintLayer prints layer n and returns when the printer stops at the
// pause after it (or finishes, for the last layer).
func (p *Printer) PrintLayer(ctx context.Context, jobID string, n int) error {
	p.mu.Lock()
	if p.job != jobID {
		p.mu.Unlock()
		return errors.New("job not loaded")
	}
	if n <= p.printed {
		p.mu.Unlock()
		return nil
	}
	state, _, _, perr := p.stateLocked()
	started, last := p.started, n == p.layers
	p.mu.Unlock()

	switch {
	case !started:
		if n != 1 {
			return fmt.Errorf("layer %d asked before the print started", n)
		}
		if state == "RUNNING" || state == "PREPARE" || state == "PAUSE" {
			return fmt.Errorf("the printer is busy (%s): finish or cancel that print on the printer first", strings.ToLower(state))
		}
		if err := p.send(p.startCmd()); err != nil {
			return err
		}
		p.logf("print started; the printer heats up and levels the bed before layer 1")
		p.mu.Lock()
		p.started = true
		p.mu.Unlock()
		// Wait for the printer to take the job before watching for the pause.
		if err := p.waitFor(ctx, 3*time.Minute, func(s string) bool { return s == "PREPARE" || s == "RUNNING" }); err != nil {
			p.mu.Lock()
			p.started = false
			p.mu.Unlock()
			return fmt.Errorf("the printer did not start the job: %w", err)
		}
	case state == "PAUSE":
		if perr != 0 {
			return fmt.Errorf("the printer is paused with error %08X: fix it on the printer and resume there", perr)
		}
		if err := p.resume(ctx); err != nil {
			return err
		}
	}
	// Running: wait for the pause after this layer, or the end.
	if err := p.waitFor(ctx, 0, func(s string) bool {
		return s == "PAUSE" || s == "FINISH" || s == "FAILED" || s == "IDLE"
	}); err != nil {
		return err
	}
	p.mu.Lock()
	state, _, _, perr = p.stateLocked()
	p.mu.Unlock()
	switch {
	case state == "FAILED", state == "IDLE":
		return fmt.Errorf("the print ended on the printer (%s)", strings.ToLower(state))
	case state == "FINISH" && !last:
		return errors.New("the printer finished before the paid layers did")
	case state == "PAUSE" && perr != 0:
		return fmt.Errorf("the printer paused with error %08X: fix it on the printer and resume there", perr)
	case state == "PAUSE" && last:
		return errors.New("the printer paused on the last layer")
	}
	p.mu.Lock()
	p.printed = n
	p.mu.Unlock()
	return nil
}

// resume sends resume until the printer leaves the pause.
func (p *Printer) resume(ctx context.Context) error {
	for i := 0; i < 4; i++ {
		if err := p.send(map[string]any{"command": "resume", "param": ""}); err != nil {
			return err
		}
		err := p.waitFor(ctx, 10*time.Second, func(s string) bool { return s != "PAUSE" })
		if err == nil {
			return nil
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
	}
	return errors.New("the printer did not resume")
}

// waitFor waits until the printer's gcode_state satisfies ok; timeout 0
// waits as long as ctx allows.
func (p *Printer) waitFor(ctx context.Context, timeout time.Duration, ok func(string) bool) error {
	var deadline <-chan time.Time
	if timeout > 0 {
		t := time.NewTimer(timeout)
		defer t.Stop()
		deadline = t.C
	}
	for {
		p.mu.Lock()
		state, _, _, _ := p.stateLocked()
		ch := p.changed
		connected := p.conn != nil
		p.mu.Unlock()
		if connected && ok(state) {
			return nil
		}
		select {
		case <-ch:
		case <-ctx.Done():
			return ctx.Err()
		case <-deadline:
			return fmt.Errorf("timed out (printer state %q)", strings.ToLower(state))
		}
	}
}

// Stop cancels the print on the printer, which parks and cools down.
func (p *Printer) Stop(_ context.Context, jobID string) error {
	p.mu.Lock()
	mine, started := p.job == jobID, p.started
	p.mu.Unlock()
	if !mine || !started {
		return nil
	}
	if err := p.send(map[string]any{"command": "stop", "param": ""}); err != nil {
		return err
	}
	p.logf("stop sent to the printer")
	return nil
}

// Done is called after the last layer; the file's own end G-code already ran.
func (p *Printer) Done(context.Context, string) error { return nil }

// PauseGCode is put after each paid layer except the last: lift the nozzle
// off the part, wait for the agent's resume, go back down.
func PauseGCode(lift float64) string {
	if lift <= 0 {
		lift = 1
	}
	z := strconv.FormatFloat(lift, 'f', 2, 64)
	return "; PAYPRINT: pause until the next layer is paid\nG91\nG1 Z" + z + " F600\nG90\nM400 U1\nG91\nG1 Z-" + z + " F600\nG90\n; PAYPRINT: resumed\n"
}

// WithPauses returns the G-code with PauseGCode inserted at the end of every
// layer but the last. ends are the byte offsets where layers end; each must
// be at a line start.
func WithPauses(g []byte, ends []int64, lift float64) ([]byte, error) {
	if len(ends) == 0 || ends[len(ends)-1] != int64(len(g)) {
		return nil, errors.New("layer ends do not match the file")
	}
	pause := PauseGCode(lift)
	// G90 at the end of the pause also makes extrusion absolute, as in
	// Marlin; a file that extrudes in relative mode (M83, as Bambu Studio
	// writes) gets M83 back, or its next moves would extrude wrongly.
	relPause := strings.Replace(pause, "; PAYPRINT: resumed", "M83\n; PAYPRINT: resumed", 1)
	relE := false
	var out bytes.Buffer
	out.Grow(len(g) + len(ends)*len(relPause))
	prev := int64(0)
	for i, e := range ends {
		if e < prev || e > int64(len(g)) || (e > 0 && e < int64(len(g)) && g[e-1] != '\n') {
			return nil, fmt.Errorf("layer %d ends at %d, not at a line start", i+1, e)
		}
		out.Write(g[prev:e])
		relE = extrusionMode(g[prev:e], relE)
		if i < len(ends)-1 {
			if e > 0 && g[e-1] != '\n' {
				out.WriteByte('\n')
			}
			if relE {
				out.WriteString(relPause)
			} else {
				out.WriteString(pause)
			}
		}
		prev = e
	}
	return out.Bytes(), nil
}

// Make3MF wraps plate G-code in the minimal 3MF archive that project_file
// prints: Metadata/plate_1.gcode with its MD5.
func Make3MF(g []byte) ([]byte, error) {
	var buf bytes.Buffer
	z := zip.NewWriter(&buf)
	sum := md5.Sum(g) //nolint:gosec // file check
	files := []struct {
		name string
		data []byte
	}{
		{"[Content_Types].xml", []byte(`<?xml version="1.0" encoding="UTF-8"?>
<Types xmlns="http://schemas.openxmlformats.org/package/2006/content-types">
 <Default Extension="rels" ContentType="application/vnd.openxmlformats-package.relationships+xml"/>
 <Default Extension="model" ContentType="application/vnd.ms-package.3dmanufacturing-3dmodel+xml"/>
 <Default Extension="gcode" ContentType="text/x.gcode"/>
</Types>
`)},
		{"_rels/.rels", []byte(`<?xml version="1.0" encoding="UTF-8"?>
<Relationships xmlns="http://schemas.openxmlformats.org/package/2006/relationships">
 <Relationship Target="/3D/3dmodel.model" Id="rel-1" Type="http://schemas.microsoft.com/3dmanufacturing/2013/01/3dmodel"/>
</Relationships>
`)},
		{"3D/3dmodel.model", []byte(`<?xml version="1.0" encoding="UTF-8"?>
<model unit="millimeter" xml:lang="en-US" xmlns="http://schemas.microsoft.com/3dmanufacturing/core/2015/02">
 <metadata name="Application">PayPrint</metadata>
 <resources/>
 <build/>
</model>
`)},
		{"Metadata/plate_1.gcode", g},
		{"Metadata/plate_1.gcode.md5", []byte(strings.ToUpper(hex.EncodeToString(sum[:])))},
	}
	for _, f := range files {
		w, err := z.Create(f.name)
		if err != nil {
			return nil, err
		}
		if _, err := w.Write(f.data); err != nil {
			return nil, err
		}
	}
	if err := z.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// extrusionMode returns whether extrusion is relative after the lines in b,
// given the mode before them: M83 and G91 make it relative, M82 and G90
// absolute.
func extrusionMode(b []byte, rel bool) bool {
	for len(b) > 0 {
		line := b
		if i := bytes.IndexByte(b, '\n'); i >= 0 {
			line, b = b[:i], b[i+1:]
		} else {
			b = nil
		}
		if i := bytes.IndexByte(line, ';'); i >= 0 {
			line = line[:i]
		}
		f := bytes.Fields(line)
		if len(f) == 0 {
			continue
		}
		switch strings.ToUpper(string(f[0])) {
		case "M83", "G91":
			rel = true
		case "M82", "G90":
			rel = false
		}
	}
	return rel
}
