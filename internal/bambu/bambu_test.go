package bambu

import (
	"context"
	"strings"
	"testing"
	"time"
)

func threeLayers() ([]byte, []int64) {
	l1 := "G28\nG1 Z0.2\nG1 X10 E1\n"
	l2 := "G1 Z0.4\nG1 X20 E1\n"
	l3 := "G1 Z0.6\nG1 X30 E1\nM104 S0\n"
	g := []byte(l1 + l2 + l3)
	return g, []int64{int64(len(l1)), int64(len(l1 + l2)), int64(len(g))}
}

func TestWithPausesPutsAPauseAfterEveryLayerButTheLast(t *testing.T) {
	g, ends := threeLayers()
	out, err := WithPauses(g, ends, 0)
	if err != nil {
		t.Fatal(err)
	}
	s := string(out)
	if strings.Count(s, "M400 U1") != 2 {
		t.Fatalf("%d pauses:\n%s", strings.Count(s, "M400 U1"), s)
	}
	if strings.ReplaceAll(s, PauseGCode(0), "") != string(g) {
		t.Fatal("the file changed apart from the pauses")
	}
	if !strings.HasPrefix(s[ends[0]:], PauseGCode(0)) || !strings.HasSuffix(s, "M104 S0\n") {
		t.Fatalf("pause not at the layer end:\n%s", s)
	}
	if _, err := WithPauses(g, []int64{5, int64(len(g))}, 0); err == nil {
		t.Fatal("accepted a layer end inside a line")
	}
	if _, err := WithPauses(g, []int64{3}, 0); err == nil {
		t.Fatal("accepted ends that do not cover the file")
	}
}

// The full LAN flow against a fake printer: upload over FTPS with session
// reuse, start with project_file, stop at the pause after each layer,
// resume only when the next layer is asked for, finish on the last.
func TestPrintLayerByLayerOnFakePrinter(t *testing.T) {
	f := newFakePrinter(t)
	p := f.printer()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	if msg, err := p.Check(ctx); err != nil || !strings.Contains(msg, "IDLE") {
		t.Fatalf("check: %q %v", msg, err)
	}
	p.Connect(ctx)
	g, ends := threeLayers()
	if err := p.Load(ctx, "job-1234567890", g, ends); err != nil {
		t.Fatal(err)
	}
	if _, ok := f.files["payprint-job-1234.gcode.3mf"]; !ok {
		t.Fatalf("uploaded files: %v", f.files)
	}
	for n := 1; n <= 3; n++ {
		if err := p.PrintLayer(ctx, "job-1234567890", n); err != nil {
			t.Fatalf("layer %d: %v", n, err)
		}
		f.mu.Lock()
		state, layer := f.state, f.layer
		f.mu.Unlock()
		want := "PAUSE"
		if n == 3 {
			want = "FINISH"
		}
		if state != want || layer != n {
			t.Fatalf("after layer %d: printer %s at %d", n, state, layer)
		}
		// Not paid yet: the printer stays paused.
		time.Sleep(3 * f.step)
		f.mu.Lock()
		if f.layer != n {
			t.Fatalf("printer went on to layer %d without being asked", f.layer)
		}
		f.mu.Unlock()
	}
	if got := strings.Join(f.commands(), ","); got != "project_file,resume,resume" {
		t.Fatalf("commands %s", got)
	}
	// A repeated layer is not printed again.
	if err := p.PrintLayer(ctx, "job-1234567890", 3); err != nil {
		t.Fatal(err)
	}
	if len(f.commands()) != 3 {
		t.Fatalf("repeated layer sent %v", f.commands())
	}
}

// A stop sends stop to the printer and the next layer is refused.
func TestStopCancelsThePrint(t *testing.T) {
	f := newFakePrinter(t)
	p := f.printer()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	p.Connect(ctx)
	g, ends := threeLayers()
	if err := p.Load(ctx, "job-1", g, ends); err != nil {
		t.Fatal(err)
	}
	if err := p.PrintLayer(ctx, "job-1", 1); err != nil {
		t.Fatal(err)
	}
	if err := p.Stop(ctx, "job-1"); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(2 * time.Second)
	for {
		f.mu.Lock()
		s := f.state
		f.mu.Unlock()
		if s == "FAILED" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("printer state %s after stop", s)
		}
		time.Sleep(5 * time.Millisecond)
	}
	if got := strings.Join(f.commands(), ","); got != "project_file,stop" {
		t.Fatalf("commands %s", got)
	}
}

func TestWrongAccessCodeIsExplained(t *testing.T) {
	f := newFakePrinter(t)
	p := f.printer()
	p.AccessCode = "wrong"
	_, err := p.Check(context.Background())
	if err == nil || !strings.Contains(err.Error(), "access code") {
		t.Fatalf("err %v", err)
	}
}

// Bambu Studio extrudes in relative mode; the pause's G90 would switch
// extrusion to absolute, so M83 must follow it, and only in such files.
func TestPauseRestoresRelativeExtrusion(t *testing.T) {
	g := []byte("G90\nM83\nG1 Z0.2\nG1 X1 E.1\nG1 Z0.4\nG1 X2 E.1\nG1 Z0.6\nG1 X3 E.1\n")
	ends := []int64{int64(strings.Index(string(g), "G1 Z0.4")), int64(strings.Index(string(g), "G1 Z0.6")), int64(len(g))}
	out, err := WithPauses(g, ends, 0)
	if err != nil {
		t.Fatal(err)
	}
	if n := strings.Count(string(out), "M400 U1\nG91\nG1 Z-1.00 F600\nG90\nM83\n"); n != 2 {
		t.Fatalf("%d pauses restore M83:\n%s", n, out)
	}
	abs, _ := WithPauses([]byte("M82\nG1 X1 E1\nG1 Z0.4\nG1 X2 E2\n"), []int64{11, 34}, 0)
	if strings.Contains(string(abs), "M83") {
		t.Fatalf("M83 added to an absolute file:\n%s", abs)
	}
}
