package dnsproxy

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"log"
	"net"
	"strings"
	"testing"
	"time"
)

var exampleQuery = []byte{
	0x12, 0x34, 0x01, 0x00, 0x00, 0x01, 0, 0, 0, 0, 0, 0,
	7, 'm', 'a', 'r', 'i', 'a', 'd', 'b', 0, 0, 1, 0, 1,
}

func testListeners(t *testing.T) (net.PacketConn, net.Listener) {
	t.Helper()
	udp, err := net.ListenPacket("udp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	tcp, err := net.Listen("tcp4", udp.LocalAddr().String())
	if err != nil {
		_ = udp.Close()
		t.Fatal(err)
	}
	return udp, tcp
}

func testProxy(t *testing.T, upstream string, limit int) string {
	t.Helper()
	udp, tcp := testListeners(t)
	ctx, cancel := context.WithCancel(context.Background())
	result := make(chan error, 1)
	go func() { result <- serve(ctx, udp, tcp, upstream, time.Second, limit) }()
	t.Cleanup(func() {
		cancel()
		if err := <-result; err != nil {
			t.Errorf("stop proxy: %v", err)
		}
	})
	return udp.LocalAddr().String()
}

func TestProxyForwardsUDPAndRepeatedTCPRequests(t *testing.T) {
	udp, tcp := testListeners(t)
	defer udp.Close()
	defer tcp.Close()
	go func() {
		buf := make([]byte, maxDNSMessage)
		n, addr, err := udp.ReadFrom(buf)
		if err == nil {
			reply := append([]byte(nil), buf[:n]...)
			reply[2] |= 0x80
			_, _ = udp.WriteTo(reply, addr)
		}
	}()
	go func() {
		for i := 0; i < 2; i++ {
			conn, err := tcp.Accept()
			if err != nil {
				return
			}
			query, err := readFrame(conn)
			if err == nil {
				query[2] |= 0x80
				_ = writeFrame(conn, query)
			}
			_ = conn.Close()
		}
	}()
	proxy := testProxy(t, udp.LocalAddr().String(), 4)
	for _, protocol := range []string{"udp", "tcp"} {
		t.Run(protocol, func(t *testing.T) {
			conn, err := net.DialTimeout(protocol, proxy, time.Second)
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()
			if err := conn.SetDeadline(time.Now().Add(2 * time.Second)); err != nil {
				t.Fatal(err)
			}
			count := 1
			if protocol == "tcp" {
				count = 2
			}
			for i := 0; i < count; i++ {
				var reply []byte
				if protocol == "udp" {
					if _, err := conn.Write(exampleQuery); err != nil {
						t.Fatal(err)
					}
					buf := make([]byte, maxDNSMessage)
					n, err := conn.Read(buf)
					if err != nil {
						t.Fatal(err)
					}
					reply = buf[:n]
				} else {
					if err := writeFrame(conn, exampleQuery); err != nil {
						t.Fatal(err)
					}
					reply, err = readFrame(conn)
					if err != nil {
						t.Fatal(err)
					}
				}
				expected := append([]byte(nil), exampleQuery...)
				expected[2] |= 0x80
				if !bytes.Equal(reply, expected) {
					t.Fatalf("unexpected DNS response: %x", reply)
				}
			}
		})
	}
}

func TestProxyReturnsFailureForInvalidUpstreamResponse(t *testing.T) {
	udp, tcp := testListeners(t)
	defer udp.Close()
	defer tcp.Close()
	go func() {
		buf := make([]byte, maxDNSMessage)
		n, addr, err := udp.ReadFrom(buf)
		if err == nil {
			reply := append([]byte(nil), buf[:n]...)
			reply[0]++
			reply[2] |= 0x80
			_, _ = udp.WriteTo(reply, addr)
		}
	}()
	proxy := testProxy(t, udp.LocalAddr().String(), 2)
	conn, err := net.DialTimeout("udp", proxy, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(2 * time.Second))
	if _, err := conn.Write(exampleQuery); err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 512)
	n, err := conn.Read(buf)
	if err != nil {
		t.Fatal(err)
	}
	reply := buf[:n]
	if len(reply) != len(exampleQuery) || reply[0] != exampleQuery[0] || reply[1] != exampleQuery[1] ||
		reply[2]&0x80 == 0 || reply[3]&0x0f != 2 || !bytes.Equal(reply[12:], exampleQuery[12:]) {
		t.Fatalf("invalid SERVFAIL response: %x", reply)
	}
}

func TestProxyRejectsExcessConcurrentRequests(t *testing.T) {
	udp, tcp := testListeners(t)
	defer udp.Close()
	defer tcp.Close()
	received := make(chan struct{})
	go func() {
		buf := make([]byte, maxDNSMessage)
		if _, _, err := udp.ReadFrom(buf); err == nil {
			close(received)
		}
	}()
	proxy := testProxy(t, udp.LocalAddr().String(), 1)
	first, err := net.DialTimeout("udp", proxy, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer first.Close()
	if _, err := first.Write(exampleQuery); err != nil {
		t.Fatal(err)
	}
	select {
	case <-received:
	case <-time.After(time.Second):
		t.Fatal("first request did not reach upstream")
	}
	second, err := net.DialTimeout("udp", proxy, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer second.Close()
	_ = second.SetDeadline(time.Now().Add(time.Second))
	if _, err := second.Write(exampleQuery); err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 512)
	n, err := second.Read(buf)
	if err != nil || n < dnsHeaderSize || buf[3]&0x0f != 2 {
		t.Fatalf("expected SERVFAIL on overload, got %x: %v", buf[:n], err)
	}
}

func TestProxyShutdownCancelsActiveRequests(t *testing.T) {
	upstream, upstreamTCP := testListeners(t)
	defer upstream.Close()
	defer upstreamTCP.Close()
	received := make(chan struct{})
	go func() {
		buf := make([]byte, maxDNSMessage)
		if _, _, err := upstream.ReadFrom(buf); err == nil {
			close(received)
		}
	}()
	udp, tcp := testListeners(t)
	address := udp.LocalAddr().String()
	ctx, cancel := context.WithCancel(context.Background())
	result := make(chan error, 1)
	go func() { result <- serve(ctx, udp, tcp, upstream.LocalAddr().String(), 10*time.Second, 4) }()
	defer cancel()

	request, err := net.DialTimeout("udp", address, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer request.Close()
	if _, err := request.Write(exampleQuery); err != nil {
		t.Fatal(err)
	}
	select {
	case <-received:
	case <-time.After(time.Second):
		t.Fatal("request did not reach upstream")
	}
	client, err := net.DialTimeout("tcp", address, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	if _, err := client.Write([]byte{0}); err != nil {
		t.Fatal(err)
	}
	cancel()
	select {
	case err := <-result:
		if err != nil {
			t.Fatalf("stop proxy: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("proxy did not cancel its active requests")
	}
}

func TestProxyErrorLoggingIsBounded(t *testing.T) {
	var output bytes.Buffer
	now := time.Unix(100, 0)
	logger := &limitedLog{logger: log.New(&output, "", 0), now: func() time.Time { return now }}
	logger.Printf("error %d", 1)
	logger.Printf("error %d", 2)
	logger.Printf("error %d", 3)
	if strings.Contains(output.String(), "error 2") || !strings.Contains(output.String(), "error 1") {
		t.Fatalf("unexpected rate-limited output: %q", output.String())
	}
	now = now.Add(time.Second)
	logger.Printf("error %d", 4)
	logger.Printf("error %d", 5)
	logger.flush()
	if !strings.Contains(output.String(), "suppressed 2 additional errors") ||
		!strings.Contains(output.String(), "error 4") ||
		!strings.Contains(output.String(), "suppressed 1 additional errors") {
		t.Fatalf("suppressed errors were not reported: %q", output.String())
	}
}

func TestFailureReplyRejectsMalformedQuestions(t *testing.T) {
	for _, query := range [][]byte{
		nil, exampleQuery[:12], append([]byte(nil), exampleQuery[:len(exampleQuery)-1]...),
	} {
		if reply := failureReply(query); reply != nil {
			t.Fatalf("malformed query received response %x", reply)
		}
	}
}

func TestReadFrameRejectsTruncation(t *testing.T) {
	var header [2]byte
	binary.BigEndian.PutUint16(header[:], dnsHeaderSize)
	_, err := readFrame(bytes.NewReader(append(header[:], 1)))
	if !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("expected truncated frame error, got %v", err)
	}
}
