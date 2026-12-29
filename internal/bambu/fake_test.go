package bambu

import (
	"archive/zip"
	"bufio"
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"math/big"
	"net"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakePrinter is a Bambu Lab printer as seen on the LAN: an MQTT broker on
// TLS and an implicit-FTPS server that, like the real one, refuses a data
// connection that does not resume the control connection's TLS session.
// It "prints" an uploaded file: it runs until each M400 U1 and pauses
// there, resumes on the resume command, and finishes at the end.
type fakePrinter struct {
	t      *testing.T
	serial string
	code   string
	cfg    *tls.Config
	mqttLn net.Listener
	ftpLn  net.Listener

	mu      sync.Mutex
	files   map[string][]byte
	state   string
	layer   int // pauses passed
	pauses  int // pauses in the started file
	clients []*fakeClient
	cmds    []map[string]any
	step    time.Duration
}

type fakeClient struct {
	c  net.Conn
	mu sync.Mutex
}

func selfSigned(t *testing.T) tls.Certificate {
	key, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	tpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "fake-bambu"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour)}
	der, err := x509.CreateCertificate(rand.Reader, tpl, tpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}
}

func newFakePrinter(t *testing.T) *fakePrinter {
	f := &fakePrinter{t: t, serial: "01P00A000000001", code: "12345678", files: map[string][]byte{}, state: "IDLE", step: 30 * time.Millisecond}
	f.cfg = &tls.Config{Certificates: []tls.Certificate{selfSigned(t)}}
	var err error
	if f.mqttLn, err = tls.Listen("tcp", "127.0.0.1:0", f.cfg); err != nil {
		t.Fatal(err)
	}
	if f.ftpLn, err = tls.Listen("tcp", "127.0.0.1:0", f.cfg); err != nil {
		t.Fatal(err)
	}
	go f.acceptMQTT()
	go f.acceptFTP()
	t.Cleanup(func() { f.mqttLn.Close(); f.ftpLn.Close() })
	return f
}

func (f *fakePrinter) printer() *Printer {
	return &Printer{Host: "127.0.0.1", Serial: f.serial, AccessCode: f.code, Model: "H2S",
		MQTTAddr: f.mqttLn.Addr().String(), FTPAddr: f.ftpLn.Addr().String()}
}

// --- MQTT ------------------------------------------------------------------

func readPacket(r *bufio.Reader) (byte, []byte, error) {
	typ, err := r.ReadByte()
	if err != nil {
		return 0, nil, err
	}
	n, mult := 0, 1
	for {
		b, err := r.ReadByte()
		if err != nil {
			return 0, nil, err
		}
		n += int(b&0x7f) * mult
		if b&0x80 == 0 {
			break
		}
		mult *= 128
	}
	body := make([]byte, n)
	_, err = io.ReadFull(r, body)
	return typ, body, err
}

func (c *fakeClient) write(typ byte, body []byte) {
	h := []byte{typ}
	n := len(body)
	for {
		d := byte(n % 128)
		n /= 128
		if n > 0 {
			d |= 0x80
		}
		h = append(h, d)
		if n == 0 {
			break
		}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	_, _ = c.c.Write(append(h, body...))
}

func str(b []byte) (string, []byte) {
	n := int(binary.BigEndian.Uint16(b))
	return string(b[2 : 2+n]), b[2+n:]
}

func (f *fakePrinter) acceptMQTT() {
	for {
		c, err := f.mqttLn.Accept()
		if err != nil {
			return
		}
		go f.serveMQTT(c)
	}
}

func (f *fakePrinter) serveMQTT(nc net.Conn) {
	defer nc.Close()
	r := bufio.NewReader(nc)
	cl := &fakeClient{c: nc}
	typ, body, err := readPacket(r)
	if err != nil || typ != 0x10 {
		return
	}
	_, rest := str(body) // "MQTT"
	rest = rest[4:]      // level, flags, keepalive
	_, rest = str(rest)  // client id
	user, rest := str(rest)
	pass, _ := str(rest)
	if user != "bblp" || pass != f.code {
		cl.write(0x20, []byte{0, 5})
		return
	}
	cl.write(0x20, []byte{0, 0})
	f.mu.Lock()
	f.clients = append(f.clients, cl)
	f.mu.Unlock()
	for {
		typ, body, err := readPacket(r)
		if err != nil {
			return
		}
		switch typ >> 4 {
		case 8: // SUBSCRIBE
			cl.write(0x90, []byte{body[0], body[1], 0})
		case 12: // PINGREQ
			cl.write(0xD0, nil)
		case 3: // PUBLISH
			topic, payload := str(body)
			if topic != "device/"+f.serial+"/request" {
				continue
			}
			f.onRequest(payload)
		case 14:
			return
		}
	}
}

func (f *fakePrinter) publish(m map[string]any) {
	b, _ := json.Marshal(map[string]any{"print": m})
	p := binary.BigEndian.AppendUint16(nil, uint16(len("device/"+f.serial+"/report")))
	p = append(p, "device/"+f.serial+"/report"...)
	p = append(p, b...)
	f.mu.Lock()
	cls := append([]*fakeClient(nil), f.clients...)
	f.mu.Unlock()
	for _, c := range cls {
		c.write(0x30, p)
	}
}

func (f *fakePrinter) report() {
	f.mu.Lock()
	m := map[string]any{"command": "push_status", "gcode_state": f.state, "layer_num": f.layer, "total_layer_num": f.pauses + 1, "print_error": 0, "nozzle_temper": 220.0, "bed_temper": 60.0}
	f.mu.Unlock()
	f.publish(m)
}

func (f *fakePrinter) set(state string) {
	f.mu.Lock()
	f.state = state
	f.mu.Unlock()
	f.report()
}

func (f *fakePrinter) onRequest(payload []byte) {
	var m map[string]map[string]any
	if json.Unmarshal(payload, &m) != nil {
		return
	}
	if _, ok := m["pushing"]; ok {
		f.report()
		return
	}
	cmd := m["print"]
	if cmd == nil {
		return
	}
	f.mu.Lock()
	f.cmds = append(f.cmds, cmd)
	f.mu.Unlock()
	switch cmd["command"] {
	case "project_file":
		url, _ := cmd["url"].(string)
		name := url[strings.LastIndex(url, "/")+1:]
		f.mu.Lock()
		data, ok := f.files[name]
		f.mu.Unlock()
		if !ok {
			f.publish(map[string]any{"command": "project_file", "result": "fail", "reason": "file not found"})
			return
		}
		zr, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
		if err != nil {
			f.publish(map[string]any{"command": "project_file", "result": "fail", "reason": "bad 3mf"})
			return
		}
		var g []byte
		for _, zf := range zr.File {
			if zf.Name == "Metadata/plate_1.gcode" {
				rc, _ := zf.Open()
				g, _ = io.ReadAll(rc)
				rc.Close()
			}
		}
		f.mu.Lock()
		f.pauses, f.layer = strings.Count(string(g), "M400 U1"), 0
		f.mu.Unlock()
		go func() {
			f.set("PREPARE")
			time.Sleep(f.step)
			f.run()
		}()
	case "resume":
		f.mu.Lock()
		paused := f.state == "PAUSE"
		f.mu.Unlock()
		if paused {
			go f.run()
		}
	case "stop":
		f.set("FAILED")
	}
}

// run prints up to the next pause or the end.
func (f *fakePrinter) run() {
	f.set("RUNNING")
	time.Sleep(f.step)
	f.mu.Lock()
	if f.state != "RUNNING" {
		f.mu.Unlock()
		return
	}
	f.layer++
	done := f.layer > f.pauses
	f.mu.Unlock()
	if done {
		f.set("FINISH")
	} else {
		f.set("PAUSE")
	}
}

func (f *fakePrinter) commands() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []string
	for _, c := range f.cmds {
		out = append(out, fmt.Sprint(c["command"]))
	}
	return out
}

// --- FTPS ------------------------------------------------------------------

func (f *fakePrinter) acceptFTP() {
	for {
		c, err := f.ftpLn.Accept()
		if err != nil {
			return
		}
		go f.serveFTP(c)
	}
}

func (f *fakePrinter) serveFTP(nc net.Conn) {
	defer nc.Close()
	r := bufio.NewReader(nc)
	say := func(s string) { fmt.Fprintf(nc, "%s\r\n", s) }
	say("220 fake bambu ftp")
	var data net.Listener
	authed := false
	for {
		line, err := r.ReadString('\n')
		if err != nil {
			return
		}
		verb, arg, _ := strings.Cut(strings.TrimSpace(line), " ")
		switch strings.ToUpper(verb) {
		case "USER":
			say("331 password please")
		case "PASS":
			if arg != f.code {
				say("530 login incorrect")
				continue
			}
			authed = true
			say("230 ok")
		case "PBSZ", "PROT", "TYPE":
			say("200 ok")
		case "PASV":
			if !authed {
				say("530 log in")
				continue
			}
			data, _ = tls.Listen("tcp", "127.0.0.1:0", f.cfg)
			port := data.Addr().(*net.TCPAddr).Port
			say(fmt.Sprintf("227 Entering Passive Mode (192,168,1,99,%d,%d)", port/256, port%256))
		case "STOR":
			if data == nil {
				say("425 no data connection")
				continue
			}
			say("150 ok to send")
			dc, err := data.Accept()
			data.Close()
			data = nil
			if err != nil {
				say("425 failed")
				continue
			}
			tc := dc.(*tls.Conn)
			if err := tc.Handshake(); err != nil || !tc.ConnectionState().DidResume {
				dc.Close()
				say("522 SSL connection failed: session reuse required")
				continue
			}
			b, _ := io.ReadAll(dc)
			dc.Close()
			f.mu.Lock()
			f.files[arg] = b
			f.mu.Unlock()
			say("226 transfer complete " + strconv.Itoa(len(b)))
		case "QUIT":
			say("221 bye")
			return
		default:
			say("502 not implemented")
		}
	}
}
