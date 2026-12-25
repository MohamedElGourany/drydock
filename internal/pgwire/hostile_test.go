package pgwire

import (
	"context"
	"encoding/binary"
	"io"
	"net"
	"testing"
	"time"
)

// A server that lies about sizes or answers nonsense must not hang or crash the
// client, or make it allocate what was only announced.
func FuzzServerMessages(f *testing.F) {
	ok := "R\x00\x00\x00\x08\x00\x00\x00\x00Z\x00\x00\x00\x05I"
	f.Add([]byte(ok + "T\x00\x00\x00\x06\x00\x00C\x00\x00\x00\x0dSELECT 0\x00Z\x00\x00\x00\x05I"))
	f.Add([]byte(ok + "D\x3f\xff\xff\xff\x00\x01"))
	f.Add([]byte(ok + "D\x00\x00\x00\x0a\x00\x01\x7f\xff\xff\xff"))
	f.Add([]byte(ok + "E\x00\x00\x00\x0eSFATAL\x00\x00\x00\x00"))
	f.Add([]byte("R\x00\x00\x00\x17\x00\x00\x00\x0aSCRAM-SHA-256\x00\x00"))
	f.Add([]byte("R\x00\x00\x00\x08\x00\x00\x00\x0b"))
	f.Fuzz(func(t *testing.T, answer []byte) {
		client, server := net.Pipe()
		go func() {
			go io.Copy(io.Discard, server)
			server.Write(answer)
			server.Close()
		}()
		client.SetDeadline(time.Now().Add(5 * time.Second))
		c, err := handshake(context.Background(), Config{Host: "/x", User: "u", Password: "p"}, "disable", client)
		if err != nil {
			client.Close()
			return
		}
		c.Exec(context.Background(), "SELECT 1")
		c.Close()
	})
}

func TestNoPlaintextAfterTLSRequest(t *testing.T) {
	client, server := net.Pipe()
	go func() {
		io.ReadFull(server, make([]byte, 8))
		// 'S', and right behind it a forged answer that a buffered reader would
		// later take for part of the encrypted session.
		forged := append([]byte{'S', 'R'}, binary.BigEndian.AppendUint32(nil, 8)...)
		server.Write(append(forged, 0, 0, 0, 0))
		io.Copy(io.Discard, server)
	}()
	client.SetDeadline(time.Now().Add(5 * time.Second))
	if _, err := handshake(context.Background(), Config{Host: "db", User: "u"}, "require", client); err == nil {
		t.Error("accepted data that was sent before the encryption began")
	}
	server.Close()
}
