// Command payprint-agent connects a printer to a PayPrint server. Run it on
// a computer on the same network as the printer; it opens the operator page
// in the browser.
package main

import (
	"errors"
	"flag"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"runtime"
	"time"

	"github.com/grigoscope/payprint/internal/agent"
)

func main() {
	port := flag.Int("port", 8765, "port of the operator page on this computer")
	noBrowser := flag.Bool("no-browser", false, "do not open the operator page")
	config := flag.String("config", "", "config file (default: the user config folder)")
	flag.Parse()

	path := *config
	if path == "" {
		p, err := agent.ConfigPath()
		if err != nil {
			fail(err)
		}
		path = p
	}
	app := agent.NewApp(path)
	addr := fmt.Sprintf("127.0.0.1:%d", *port)
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		fail(fmt.Errorf("port %d is busy (is the agent already running?): %w", *port, err))
	}
	url := "http://" + addr + "/"
	app.Logf("PayPrint printer agent %s", agent.Version)
	app.Logf("operator page: %s  (keep this window open while printing; close it to quit)", url)
	app.Logf("settings file: %s", path)
	if !*noBrowser {
		go func() { time.Sleep(300 * time.Millisecond); openBrowser(url) }()
	}
	srv := &http.Server{Handler: app.Handler(addr), ReadHeaderTimeout: 10 * time.Second}
	if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
		fail(err)
	}
}

func openBrowser(url string) {
	var cmd *exec.Cmd
	switch runtime.GOOS {
	case "windows":
		cmd = exec.Command("rundll32", "url.dll,FileProtocolHandler", url)
	case "darwin":
		cmd = exec.Command("open", url)
	default:
		cmd = exec.Command("xdg-open", url)
	}
	_ = cmd.Start()
}

func fail(err error) {
	fmt.Fprintln(os.Stderr, "error:", err)
	if runtime.GOOS == "windows" {
		fmt.Fprintln(os.Stderr, "press Enter to close")
		_, _ = fmt.Scanln()
	}
	os.Exit(1)
}
