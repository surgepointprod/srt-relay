package main

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"time"
)

// zmtpReq is a minimal pure-Go ZMTP 3.x REQ client (NULL mechanism) sufficient to talk to
// ffmpeg's zmq filter (a ZMQ REP socket). No libzmq / CGo dependency.
type zmtpReq struct {
	conn net.Conn
}

var zmtpGreeting = func() []byte {
	g := make([]byte, 64)
	g[0] = 0xFF
	g[9] = 0x7F
	g[10] = 3 // major
	g[11] = 0 // minor
	copy(g[12:32], "NULL")
	g[32] = 0 // as-server = false
	return g
}()

func zmtpProp(name, val string) []byte {
	b := []byte{byte(len(name))}
	b = append(b, name...)
	var l [4]byte
	binary.BigEndian.PutUint32(l[:], uint32(len(val)))
	b = append(b, l[:]...)
	return append(b, val...)
}

// zmtpDial connects to a ZMTP REP endpoint such as "127.0.0.1:15555" and performs the handshake.
func zmtpDial(addr string, timeout time.Duration) (*zmtpReq, error) {
	c, err := net.DialTimeout("tcp", addr, timeout)
	if err != nil {
		return nil, err
	}
	_ = c.SetDeadline(time.Now().Add(timeout))
	if _, err := c.Write(zmtpGreeting); err != nil {
		c.Close()
		return nil, err
	}
	g := make([]byte, 64)
	if _, err := io.ReadFull(c, g); err != nil {
		c.Close()
		return nil, fmt.Errorf("zmtp greeting: %w", err)
	}
	if g[0] != 0xFF || g[9] != 0x7F {
		c.Close()
		return nil, errors.New("zmtp: bad greeting signature")
	}
	if g[10] < 3 {
		c.Close()
		return nil, fmt.Errorf("zmtp: unsupported version %d.%d", g[10], g[11])
	}
	body := append([]byte{5}, "READY"...)
	body = append(body, zmtpProp("Socket-Type", "REQ")...)
	if _, err := c.Write(append([]byte{0x04, byte(len(body))}, body...)); err != nil {
		c.Close()
		return nil, err
	}
	flags, data, err := zmtpReadFrame(c)
	if err != nil {
		c.Close()
		return nil, fmt.Errorf("zmtp ready: %w", err)
	}
	if flags&0x04 == 0 || len(data) < 6 || string(data[1:6]) != "READY" {
		c.Close()
		return nil, errors.New("zmtp: expected READY")
	}
	_ = c.SetDeadline(time.Time{})
	return &zmtpReq{conn: c}, nil
}

func zmtpReadFrame(c net.Conn) (flags byte, data []byte, err error) {
	var h [2]byte
	if _, err = io.ReadFull(c, h[:1]); err != nil {
		return 0, nil, err
	}
	flags = h[0]
	var n uint64
	if flags&0x02 != 0 { // long frame
		var l [8]byte
		if _, err = io.ReadFull(c, l[:]); err != nil {
			return 0, nil, err
		}
		n = binary.BigEndian.Uint64(l[:])
	} else {
		if _, err = io.ReadFull(c, h[1:2]); err != nil {
			return 0, nil, err
		}
		n = uint64(h[1])
	}
	if n > 16<<20 {
		return 0, nil, errors.New("zmtp: frame too large")
	}
	data = make([]byte, n)
	_, err = io.ReadFull(c, data)
	return flags, data, err
}

func zmtpShortFrame(more bool, data []byte) []byte {
	f := byte(0)
	if more {
		f |= 0x01
	}
	return append([]byte{f, byte(len(data))}, data...)
}

// Request sends one message and returns the reply payload. libzmq REQ sockets prepend an empty
// delimiter frame, which the REP peer strips; the reply carries the same empty delimiter.
func (z *zmtpReq) Request(msg string, timeout time.Duration) (string, error) {
	_ = z.conn.SetDeadline(time.Now().Add(timeout))
	buf := append(zmtpShortFrame(true, nil), zmtpShortFrame(false, []byte(msg))...)
	if _, err := z.conn.Write(buf); err != nil {
		return "", err
	}
	var reply string
	for {
		flags, data, err := zmtpReadFrame(z.conn)
		if err != nil {
			return "", err
		}
		if len(data) > 0 {
			reply = string(data)
		}
		if flags&0x01 == 0 {
			return reply, nil
		}
	}
}

func (z *zmtpReq) Close() error { return z.conn.Close() }

// zmtpCommand dials addr, sends one ffmpeg zmq command and returns the reply ("0 Success" on success).
func zmtpCommand(addr, cmd string, timeout time.Duration) (string, error) {
	z, err := zmtpDial(addr, timeout)
	if err != nil {
		return "", err
	}
	defer z.Close()
	return z.Request(cmd, timeout)
}
