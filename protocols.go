package main

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"time"
)

// ---------- Minecraft (Java edition) ----------
//
// While the backend sleeps, server-list pings get a fake "sleeping" status
// without waking anything; a real login wakes the machine and gets a polite
// disconnect ("starting, retry in a minute"). Once ready, traffic is spliced.

type mcHandshake struct {
	Protocol  int
	NextState int // 1 status, 2 login, 3 transfer
	Legacy    bool
}

type minecraftProtocol struct{}

func (minecraftProtocol) Peek(c net.Conn) (*peekResult, error) {
	br := bufio.NewReader(c)
	first, err := br.Peek(1)
	if err != nil {
		return nil, err
	}
	p := &peekResult{br: br}
	if first[0] == 0xFE { // legacy (<1.7) server list ping: never wakes
		p.mc.Legacy = true
		return p, nil
	}
	var raw bytes.Buffer
	pkt, err := mcReadPacket(br, &raw)
	if err != nil {
		return nil, err
	}
	r := bytes.NewReader(pkt)
	if id, _ := mcReadVarInt(r); id != 0 {
		return nil, errors.New("not a minecraft handshake")
	}
	p.mc.Protocol, _ = mcReadVarInt(r)
	if _, err := mcReadString(r); err != nil {
		return nil, err
	}
	var port uint16
	if err := binary.Read(r, binary.BigEndian, &port); err != nil {
		return nil, err
	}
	p.mc.NextState, _ = mcReadVarInt(r)
	p.Buffered = raw.Bytes()
	if p.mc.NextState != 1 {
		p.Wake, p.Count = true, true
	}
	return p, nil
}

func (minecraftProtocol) Waiting(c net.Conn, p *peekResult, waking bool) bool {
	_ = c.SetDeadline(time.Now().Add(10 * time.Second))
	switch {
	case p.mc.Legacy:
		return true
	case p.mc.NextState == 1:
		text, color := "Sleeping - join to wake it up", "gray"
		if waking {
			text, color = "Starting up... join again in a moment", "yellow"
		}
		status, _ := json.Marshal(map[string]any{
			"version":     map[string]any{"name": "asleep", "protocol": p.mc.Protocol},
			"players":     map[string]any{"max": 0, "online": 0},
			"description": map[string]any{"text": text, "color": color},
		})
		var discard bytes.Buffer
		if _, err := mcReadPacket(p.br, &discard); err != nil { // status request
			return true
		}
		var out bytes.Buffer
		mcWriteVarInt(&out, 0)
		mcWriteString(&out, string(status))
		_ = mcWritePacket(c, out.Bytes())
		discard.Reset()
		if ping, err := mcReadPacket(p.br, &discard); err == nil { // ping -> pong
			_ = mcWritePacket(c, ping)
		}
		return true
	default:
		msg, _ := json.Marshal(map[string]any{"text": "The server is starting. Please try again in about a minute.", "color": "yellow"})
		var out bytes.Buffer
		mcWriteVarInt(&out, 0) // login disconnect
		mcWriteString(&out, string(msg))
		_ = mcWritePacket(c, out.Bytes())
		return true
	}
}

func mcReadVarInt(r io.ByteReader) (int, error) {
	var v uint32
	for i := 0; i < 5; i++ {
		b, err := r.ReadByte()
		if err != nil {
			return 0, err
		}
		v |= uint32(b&0x7f) << (7 * i)
		if b&0x80 == 0 {
			return int(int32(v)), nil
		}
	}
	return 0, errors.New("varint too long")
}

func mcWriteVarInt(w *bytes.Buffer, v int) {
	u := uint32(int32(v))
	for {
		if u&^0x7f == 0 {
			w.WriteByte(byte(u))
			return
		}
		w.WriteByte(byte(u&0x7f | 0x80))
		u >>= 7
	}
}

func mcReadString(r *bytes.Reader) (string, error) {
	n, err := mcReadVarInt(r)
	if err != nil || n < 0 || n > 32767*4 {
		return "", errors.New("bad string")
	}
	b := make([]byte, n)
	if _, err := io.ReadFull(r, b); err != nil {
		return "", err
	}
	return string(b), nil
}

func mcWriteString(w *bytes.Buffer, s string) {
	mcWriteVarInt(w, len(s))
	w.WriteString(s)
}

// mcReadPacket reads one length-prefixed packet, mirroring raw bytes into raw.
func mcReadPacket(br *bufio.Reader, raw *bytes.Buffer) ([]byte, error) {
	tee := &teeByteReader{br: br, raw: raw}
	n, err := mcReadVarInt(tee)
	if err != nil {
		return nil, err
	}
	if n < 0 || n > 1<<21 {
		return nil, errors.New("bad packet length")
	}
	pkt := make([]byte, n)
	if _, err := io.ReadFull(br, pkt); err != nil {
		return nil, err
	}
	raw.Write(pkt)
	return pkt, nil
}

func mcWritePacket(w io.Writer, payload []byte) error {
	var b bytes.Buffer
	mcWriteVarInt(&b, len(payload))
	b.Write(payload)
	_, err := w.Write(b.Bytes())
	return err
}

type teeByteReader struct {
	br  *bufio.Reader
	raw *bytes.Buffer
}

func (t *teeByteReader) ReadByte() (byte, error) {
	b, err := t.br.ReadByte()
	if err == nil {
		t.raw.WriteByte(b)
	}
	return b, err
}

// mcPing does a status query; used as a readiness check.
func mcPing(addr string, timeout time.Duration) bool {
	c, err := net.DialTimeout("tcp", addr, timeout)
	if err != nil {
		return false
	}
	defer c.Close()
	_ = c.SetDeadline(time.Now().Add(timeout))
	host, portS, _ := net.SplitHostPort(addr)
	var port int
	fmt.Sscan(portS, &port)
	var hs bytes.Buffer
	mcWriteVarInt(&hs, 0)
	mcWriteVarInt(&hs, -1)
	mcWriteString(&hs, host)
	_ = binary.Write(&hs, binary.BigEndian, uint16(port))
	mcWriteVarInt(&hs, 1)
	if mcWritePacket(c, hs.Bytes()) != nil || mcWritePacket(c, []byte{0}) != nil {
		return false
	}
	var raw bytes.Buffer
	pkt, err := mcReadPacket(bufio.NewReader(c), &raw)
	return err == nil && len(pkt) > 0 && pkt[0] == 0
}

// ---------- readiness checks ----------

// checkHealth evaluates an orch.health spec against host.
//
//	tcp:PORT | http:PORT/path | minecraft:PORT | udp:PORT:SENDHEX:EXPECTHEX | delay:15s | none
func checkHealth(spec, host string, runningFor time.Duration) bool {
	kind, rest, _ := strings.Cut(spec, ":")
	switch kind {
	case "none", "":
		return true
	case "delay":
		return runningFor >= parseDur(rest, 15*time.Second)
	case "tcp":
		var port int
		fmt.Sscan(rest, &port)
		return probeTCP(host, port, 2*time.Second)
	case "minecraft":
		return mcPing(net.JoinHostPort(host, rest), 3*time.Second)
	case "http":
		port, path, _ := strings.Cut(rest, "/")
		res, err := (&http.Client{Timeout: 3 * time.Second}).Get("http://" + net.JoinHostPort(host, port) + "/" + path)
		if err != nil {
			return false
		}
		res.Body.Close()
		return res.StatusCode < 500
	case "udp":
		parts := strings.SplitN(rest, ":", 3)
		if len(parts) != 3 {
			return false
		}
		send, err1 := hex.DecodeString(parts[1])
		expect, err2 := hex.DecodeString(parts[2])
		if err1 != nil || err2 != nil {
			return false
		}
		c, err := net.DialTimeout("udp", net.JoinHostPort(host, parts[0]), 2*time.Second)
		if err != nil {
			return false
		}
		defer c.Close()
		_ = c.SetDeadline(time.Now().Add(2 * time.Second))
		if _, err := c.Write(send); err != nil {
			return false
		}
		buf := make([]byte, 4096)
		n, err := c.Read(buf)
		return err == nil && bytes.Contains(buf[:n], expect)
	}
	return false
}
