package bambu

import (
	"bufio"
	"context"
	"crypto/tls"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"sync"
	"time"
)

// mqttConn is a minimal MQTT 3.1.1 client: connect with a user name and
// password, subscribe at QoS 0, publish at QoS 0, keep alive. It is all a
// Bambu Lab printer's local broker needs.
type mqttConn struct {
	c    net.Conn
	r    *bufio.Reader
	wmu  sync.Mutex
	pid  uint16
	done chan struct{}
	err  error
	once sync.Once
	// onSubAck, if set before loop, gets each SUBACK's return code
	// (0 granted, 0x80 refused).
	onSubAck func(code byte)
}

const keepAlive = 30 * time.Second

// dialMQTT connects over TLS. Bambu printers use a self-signed certificate
// on the local network, so it is not verified; the access code is the
// secret that authenticates both ways.
func dialMQTT(ctx context.Context, addr, user, pass, clientID string) (*mqttConn, error) {
	d := tls.Dialer{Config: &tls.Config{InsecureSkipVerify: true}} //nolint:gosec // printer's self-signed LAN certificate
	nc, err := d.DialContext(ctx, "tcp", addr)
	if err != nil {
		return nil, err
	}
	m := &mqttConn{c: nc, r: bufio.NewReaderSize(nc, 64<<10), done: make(chan struct{})}
	var p []byte
	p = appendStr(p, "MQTT")
	p = append(p, 4, 0xC2) // level 3.1.1; user name, password, clean session
	p = binary.BigEndian.AppendUint16(p, uint16(keepAlive/time.Second))
	p = appendStr(p, clientID)
	p = appendStr(p, user)
	p = appendStr(p, pass)
	if dl, ok := ctx.Deadline(); ok {
		_ = nc.SetDeadline(dl)
	} else {
		_ = nc.SetDeadline(time.Now().Add(15 * time.Second))
	}
	if err := m.write(0x10, p); err != nil {
		nc.Close()
		return nil, err
	}
	typ, body, err := m.read()
	if err != nil {
		nc.Close()
		return nil, fmt.Errorf("mqtt connect: %w", err)
	}
	if typ>>4 != 2 || len(body) < 2 {
		nc.Close()
		return nil, fmt.Errorf("mqtt connect: unexpected packet %#x", typ)
	}
	if body[1] != 0 {
		nc.Close()
		if body[1] == 4 || body[1] == 5 {
			return nil, errors.New("the printer refused the access code (check the access code, and that LAN-only and Developer Mode are on)")
		}
		return nil, fmt.Errorf("mqtt connect refused, code %d", body[1])
	}
	_ = nc.SetDeadline(time.Time{})
	return m, nil
}

func appendStr(b []byte, s string) []byte {
	b = binary.BigEndian.AppendUint16(b, uint16(len(s)))
	return append(b, s...)
}

func (m *mqttConn) write(typ byte, body []byte) error {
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
	m.wmu.Lock()
	defer m.wmu.Unlock()
	_ = m.c.SetWriteDeadline(time.Now().Add(15 * time.Second))
	_, err := m.c.Write(append(h, body...))
	return err
}

func (m *mqttConn) read() (byte, []byte, error) {
	typ, err := m.r.ReadByte()
	if err != nil {
		return 0, nil, err
	}
	n, mult := 0, 1
	for i := 0; ; i++ {
		b, err := m.r.ReadByte()
		if err != nil {
			return 0, nil, err
		}
		n += int(b&0x7f) * mult
		if b&0x80 == 0 {
			break
		}
		mult *= 128
		if i == 3 {
			return 0, nil, errors.New("mqtt: bad remaining length")
		}
	}
	if n > 4<<20 {
		return 0, nil, errors.New("mqtt: packet too large")
	}
	body := make([]byte, n)
	if _, err := io.ReadFull(m.r, body); err != nil {
		return 0, nil, err
	}
	return typ, body, nil
}

// subscribe asks for a topic at QoS 0. The SUBACK is read by loop.
func (m *mqttConn) subscribe(topic string) error {
	m.pid++
	p := binary.BigEndian.AppendUint16(nil, m.pid)
	p = appendStr(p, topic)
	p = append(p, 0)
	return m.write(0x82, p)
}

// publish sends a QoS 0 message.
func (m *mqttConn) publish(topic string, payload []byte) error {
	p := appendStr(nil, topic)
	return m.write(0x30, append(p, payload...))
}

// loop reads packets until the connection fails, calling onMsg for every
// PUBLISH, and sends keep-alive pings. It returns the error that ended it.
func (m *mqttConn) loop(onMsg func(topic string, payload []byte)) error {
	go func() {
		t := time.NewTicker(keepAlive / 2)
		defer t.Stop()
		for {
			select {
			case <-m.done:
				return
			case <-t.C:
				if err := m.write(0xC0, nil); err != nil {
					m.close(err)
					return
				}
			}
		}
	}()
	for {
		_ = m.c.SetReadDeadline(time.Now().Add(keepAlive * 2))
		typ, body, err := m.read()
		if err != nil {
			m.close(err)
			return m.err
		}
		if typ>>4 == 9 && len(body) >= 3 && m.onSubAck != nil {
			m.onSubAck(body[2])
		}
		if typ>>4 != 3 || len(body) < 2 {
			continue // SUBACK, PINGRESP
		}
		tl := int(binary.BigEndian.Uint16(body))
		if len(body) < 2+tl {
			continue
		}
		rest := body[2+tl:]
		if qos := (typ >> 1) & 3; qos > 0 && len(rest) >= 2 {
			rest = rest[2:] // packet id; QoS 0 was asked, but be safe
		}
		onMsg(string(body[2:2+tl]), rest)
	}
}

func (m *mqttConn) close(err error) {
	m.once.Do(func() {
		m.err = err
		close(m.done)
		_ = m.write(0xE0, nil)
		m.c.Close()
	})
}
