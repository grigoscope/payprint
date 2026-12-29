package bambu

import (
	"bufio"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// upload stores data as name on the printer's storage over implicit FTPS
// (port 990, user bblp, password = access code). The printer requires the
// data connection to resume the control connection's TLS session, so both
// share one session cache and server name.
func upload(ctx context.Context, addr, user, pass, name string, data []byte) error {
	cfg := &tls.Config{
		InsecureSkipVerify: true, //nolint:gosec // printer's self-signed LAN certificate
		ServerName:         "bambu-printer",
		ClientSessionCache: tls.NewLRUClientSessionCache(4),
	}
	d := tls.Dialer{Config: cfg}
	nc, err := d.DialContext(ctx, "tcp", addr)
	if err != nil {
		return fmt.Errorf("ftps connect: %w", err)
	}
	defer nc.Close()
	if dl, ok := ctx.Deadline(); ok {
		_ = nc.SetDeadline(dl)
	} else {
		_ = nc.SetDeadline(time.Now().Add(5 * time.Minute))
	}
	r := bufio.NewReader(nc)
	cmd := func(line string, want ...int) (string, error) {
		if line != "" {
			if _, err := fmt.Fprintf(nc, "%s\r\n", line); err != nil {
				return "", err
			}
		}
		code, msg, err := readReply(r)
		if err != nil {
			return "", err
		}
		for _, w := range want {
			if code == w {
				return msg, nil
			}
		}
		verb := strings.Fields(line + " greeting")[0]
		if verb == "PASS" {
			return "", fmt.Errorf("ftps login refused (%d %s): check the access code", code, msg)
		}
		return "", fmt.Errorf("ftps %s: %d %s", verb, code, msg)
	}
	if _, err := cmd("", 220); err != nil {
		return err
	}
	if _, err := cmd("USER "+user, 331, 230); err != nil {
		return err
	}
	if _, err := cmd("PASS "+pass, 230); err != nil {
		return err
	}
	for _, c := range []string{"PBSZ 0", "PROT P", "TYPE I"} {
		if _, err := cmd(c, 200); err != nil {
			return err
		}
	}
	msg, err := cmd("PASV", 227)
	if err != nil {
		return err
	}
	port, err := pasvPort(msg)
	if err != nil {
		return err
	}
	// Connect first, send STOR, and only after the server's 150 do the TLS
	// handshake on the data connection: the server accepts it only then.
	host, _, _ := net.SplitHostPort(addr)
	var nd net.Dialer
	raw, err := nd.DialContext(ctx, "tcp", net.JoinHostPort(host, strconv.Itoa(port)))
	if err != nil {
		return fmt.Errorf("ftps data connection: %w", err)
	}
	if _, err := fmt.Fprintf(nc, "STOR %s\r\n", name); err != nil {
		raw.Close()
		return err
	}
	code, msg, err := readReply(r)
	if err != nil || (code != 150 && code != 125) {
		raw.Close()
		if err == nil {
			err = fmt.Errorf("ftps STOR: %d %s", code, msg)
		}
		return err
	}
	dc := tls.Client(raw, cfg)
	if dl, ok := ctx.Deadline(); ok {
		_ = dc.SetDeadline(dl)
	} else {
		_ = dc.SetDeadline(time.Now().Add(5 * time.Minute))
	}
	if err := dc.HandshakeContext(ctx); err != nil {
		raw.Close()
		return fmt.Errorf("ftps data connection TLS: %w", err)
	}
	if _, err := dc.Write(data); err != nil {
		dc.Close()
		return fmt.Errorf("ftps upload: %w", err)
	}
	_ = dc.CloseWrite()
	dc.Close()
	if code, msg, err = readReply(r); err != nil || code != 226 {
		if err == nil {
			err = fmt.Errorf("ftps upload not confirmed: %d %s", code, msg)
		}
		return err
	}
	_, _ = cmd("QUIT")
	return nil
}

// readReply reads one (possibly multi-line) FTP reply.
func readReply(r *bufio.Reader) (int, string, error) {
	line, err := r.ReadString('\n')
	if err != nil {
		return 0, "", err
	}
	line = strings.TrimRight(line, "\r\n")
	if len(line) < 3 {
		return 0, "", errors.New("ftps: short reply")
	}
	code, err := strconv.Atoi(line[:3])
	if err != nil {
		return 0, "", fmt.Errorf("ftps: bad reply %q", line)
	}
	msg := strings.TrimSpace(line[3:])
	if len(line) > 3 && line[3] == '-' {
		end := line[:3] + " "
		for {
			l, err := r.ReadString('\n')
			if err != nil {
				return 0, "", err
			}
			if strings.HasPrefix(l, end) {
				msg = strings.TrimSpace(strings.TrimRight(l, "\r\n")[4:])
				break
			}
		}
	}
	return code, msg, nil
}

var pasvRe = regexp.MustCompile(`(\d+),(\d+),(\d+),(\d+),(\d+),(\d+)`)

// pasvPort reads the data port from a 227 reply. The address in the reply
// is ignored: the data connection goes to the printer's own address.
func pasvPort(msg string) (int, error) {
	m := pasvRe.FindStringSubmatch(msg)
	if m == nil {
		return 0, fmt.Errorf("ftps: bad PASV reply %q", msg)
	}
	p1, _ := strconv.Atoi(m[5])
	p2, _ := strconv.Atoi(m[6])
	return p1*256 + p2, nil
}
