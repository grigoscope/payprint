//go:build klipper

package service_test

// TestGCodeJobOnKlipper prints a paid G-code job on Klipper through
// Moonraker, both unchanged: a simulated printer whose MCU runs in simulavr
// (integration/klipper). Payments use the fake chain; the on-chain side is
// covered by the testnet integration suite. Run with: make klipper

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/grigoscope/payprint/internal/fakechain"
	"github.com/grigoscope/payprint/internal/gcode/gcodetest"
	"github.com/grigoscope/payprint/internal/job"
	"github.com/grigoscope/payprint/internal/printer"
	"github.com/grigoscope/payprint/internal/service"
)

// klipperState is what Klipper itself reports about the machine.
type klipperState struct {
	Toolhead struct {
		Position  []float64 `json:"position"` // x, y, z, e
		HomedAxes string    `json:"homed_axes"`
	} `json:"toolhead"`
	Extruder  struct{ Target float64 } `json:"extruder"`
	HeaterBed struct{ Target float64 } `json:"heater_bed"`
	Fan       struct{ Speed float64 }  `json:"fan"`
	Stats     struct{ State string }   `json:"print_stats"`
}

func queryKlipper(t *testing.T, url string) klipperState {
	t.Helper()
	resp, err := http.Get(url + "/printer/objects/query?toolhead=position,homed_axes&extruder=target&heater_bed=target&fan=speed")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var out struct {
		Result struct{ Status klipperState } `json:"result"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		t.Fatal(err)
	}
	return out.Result.Status
}

func TestGCodeJobOnKlipper(t *testing.T) {
	url := os.Getenv("PAYPRINT_KLIPPER_URL")
	if url == "" {
		t.Skip("PAYPRINT_KLIPPER_URL not set (make klipper starts the simulated printer)")
	}
	// A small cup: the simulated MCU runs about 15 times slower than a real one.
	o := gcodetest.Default()
	o.Layers, o.BottomLayers, o.Radius = 5, 1, 4
	file := []byte(gcodetest.Write(o))

	e := &env{t: t, db: filepath.Join(t.TempDir(), "payprint.db"), fake: fakechain.New()}
	e.pub, e.priv, _ = ed25519.GenerateKey(rand.Reader)
	e.cfg = &service.Config{PauseAfter: time.Hour, StopAfter: time.Hour, CloseRetry: 10 * time.Millisecond, PrintRetry: time.Second}
	mr := &printer.Moonraker{URL: url, Source: func(ctx context.Context, id string) ([]byte, error) { return e.st.GCode(ctx, id) }}
	if err := mr.Check(context.Background()); err != nil {
		t.Fatalf("printer not ready: %v", err)
	}
	e.pr = mr
	e0 := queryKlipper(t, url).Toolhead.Position[3] // Klipper counts E from its start
	e.start()
	t.Cleanup(e.stop)

	ctx := context.Background()
	j, _, err := e.svc.CreateGCodeJob(ctx, "small-cup.gcode", file, "")
	if err != nil {
		t.Fatal(err)
	}
	if j, err = e.svc.OpenChannel(ctx, j.ID, e.key()); err != nil {
		t.Fatal(err)
	}
	wait := func(what string, cond func(*job.Job) bool) *job.Job {
		t.Helper()
		deadline := time.Now().Add(10 * time.Minute)
		for time.Now().Before(deadline) {
			if j := e.get(j.ID); cond(j) {
				return j
			}
			time.Sleep(50 * time.Millisecond)
		}
		evs, _ := e.svc.Events(context.Background(), j.ID, 0)
		var last []string
		for _, ev := range evs[max(0, len(evs)-5):] {
			last = append(last, ev.Type+" "+string(ev.Data))
		}
		info, _ := http.Get(url + "/printer/info")
		var state []byte
		if info != nil {
			state, _ = io.ReadAll(io.LimitReader(info.Body, 400))
			info.Body.Close()
		}
		t.Fatalf("timeout waiting for %s\nlast events: %s\nprinter: %s", what, strings.Join(last, "\n  "), state)
		return nil
	}

	const paid = 3
	for n := 1; n <= paid; n++ {
		start := time.Now()
		e.payNext(j)
		j = wait(fmt.Sprintf("layer %d printed", n), func(j *job.Job) bool { return j.PrintedLayers == n })
		k := queryKlipper(t, url)
		t.Logf("layer %d printed in %s; Klipper at X%.2f Y%.2f Z%.2f E%.4f", n, time.Since(start).Round(time.Second), k.Toolhead.Position[0], k.Toolhead.Position[1], k.Toolhead.Position[2], k.Toolhead.Position[3])
		// Klipper ends exactly where the paid bytes end, and has pushed exactly
		// the filament they extrude: nothing of layer n+1 has run.
		want := endOf(file[:j.Layers[n-1].GCode.End])
		want[3] += e0
		for i, axis := range "XYZE" {
			if math.Abs(k.Toolhead.Position[i]-want[i]) > 1e-3 {
				t.Fatalf("after layer %d Klipper %c=%.4f, the paid G-code ends at %.4f", n, axis, k.Toolhead.Position[i], want[i])
			}
		}
	}

	// Layer 4 is not paid: the printer must not move.
	before := queryKlipper(t, url).Toolhead.Position
	time.Sleep(3 * time.Second)
	if after := queryKlipper(t, url).Toolhead.Position; fmt.Sprint(after) != fmt.Sprint(before) {
		t.Fatalf("printer moved without payment: %v -> %v", before, after)
	}

	if _, err := e.svc.Stop(ctx, j.ID); err != nil {
		t.Fatal(err)
	}
	j = wait("closed", func(j *job.Job) bool { return j.State == job.StateClosed })
	if j.PrintedLayers != paid {
		t.Fatalf("printed %d layers, want %d", j.PrintedLayers, paid)
	}
	deadline := time.Now().Add(5 * time.Minute)
	for {
		evs, _ := e.svc.Events(ctx, j.ID, 0)
		if hasEvent(evs, "printer_stopped") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("no printer_stopped event: %v", types(evs))
		}
		time.Sleep(100 * time.Millisecond)
	}
	// The stop sequence ran on the machine: nozzle lifted 5 mm, heaters and
	// fan off, motors off (M84 clears the homed axes).
	k := queryKlipper(t, url)
	t.Logf("after stop, Klipper: Z=%.2f homed=%q nozzle %.0f bed %.0f fan %.1f", k.Toolhead.Position[2], k.Toolhead.HomedAxes, k.Extruder.Target, k.HeaterBed.Target, k.Fan.Speed)
	if math.Abs(k.Toolhead.Position[2]-(before[2]+5)) > 1e-6 || k.Extruder.Target != 0 || k.HeaterBed.Target != 0 || k.Fan.Speed != 0 || k.Toolhead.HomedAxes != "" {
		t.Fatalf("stop sequence not applied: Z %.3f (was %.3f), nozzle %.0f, bed %.0f, fan %.1f, homed %q",
			k.Toolhead.Position[2], before[2], k.Extruder.Target, k.HeaterBed.Target, k.Fan.Speed, k.Toolhead.HomedAxes)
	}
}

// endOf returns where a G-code prefix leaves the machine: the last X, Y, Z
// and the total extruder travel (the sample uses relative extrusion, M83).
func endOf(prefix []byte) [4]float64 {
	var p [4]float64
	for _, line := range strings.Split(string(prefix), "\n") {
		line, _, _ = strings.Cut(line, ";")
		f := strings.Fields(line)
		if len(f) == 0 || (f[0] != "G0" && f[0] != "G1") {
			continue
		}
		for _, w := range f[1:] {
			v, err := strconv.ParseFloat(w[1:], 64)
			if err != nil {
				continue
			}
			switch w[0] {
			case 'X':
				p[0] = v
			case 'Y':
				p[1] = v
			case 'Z':
				p[2] = v
			case 'E':
				p[3] += v
			}
		}
	}
	return p
}
