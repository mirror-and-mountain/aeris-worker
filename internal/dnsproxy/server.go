package dnsproxy

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"sync"
	"time"
)

const (
	dnsHeaderSize = 12
	maxDNSMessage = 65535
	proxyTimeout  = 5 * time.Second
	maxRequests   = 128
)

type limitedLog struct {
	mu         sync.Mutex
	logger     *log.Logger
	now        func() time.Time
	next       time.Time
	suppressed uint64
}

func (l *limitedLog) Printf(format string, args ...any) {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.now()
	if now.Before(l.next) {
		l.suppressed++
		return
	}
	if l.suppressed > 0 {
		l.logger.Printf("DNS proxy suppressed %d additional errors", l.suppressed)
		l.suppressed = 0
	}
	l.logger.Printf(format, args...)
	l.next = now.Add(time.Second)
}

func (l *limitedLog) flush() {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.suppressed > 0 {
		l.logger.Printf("DNS proxy suppressed %d additional errors", l.suppressed)
		l.suppressed = 0
	}
}

// Run forwards DNS queries to Docker's embedded resolver until ctx is canceled.
func Run(ctx context.Context) error {
	udp, err := net.ListenPacket("udp", ":53")
	if err != nil {
		return fmt.Errorf("listen for UDP DNS: %w", err)
	}
	tcp, err := net.Listen("tcp", ":53")
	if err != nil {
		_ = udp.Close()
		return fmt.Errorf("listen for TCP DNS: %w", err)
	}
	return serve(ctx, udp, tcp, "127.0.0.11:53", proxyTimeout, maxRequests)
}

func serve(ctx context.Context, udp net.PacketConn, tcp net.Listener, upstream string, timeout time.Duration, concurrency int) error {
	if concurrency < 1 || timeout <= 0 {
		return errors.New("DNS proxy requires positive timeout and concurrency limits")
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	defer udp.Close()
	defer tcp.Close()
	done := make(chan struct{})
	go func() {
		select {
		case <-ctx.Done():
			_ = udp.Close()
			_ = tcp.Close()
		case <-done:
		}
	}()
	defer close(done)

	sem := make(chan struct{}, concurrency)
	errs := make(chan error, 2)
	var workers sync.WaitGroup
	logger := &limitedLog{logger: log.Default(), now: time.Now}
	go func() {
		buf := make([]byte, maxDNSMessage)
		for {
			n, addr, err := udp.ReadFrom(buf)
			if err != nil {
				errs <- fmt.Errorf("read UDP DNS: %w", err)
				return
			}
			query := append([]byte(nil), buf[:n]...)
			select {
			case sem <- struct{}{}:
				workers.Add(1)
				go func() {
					defer workers.Done()
					defer func() { <-sem }()
					reply, err := exchange(ctx, "udp", upstream, query, timeout)
					if err != nil {
						if ctx.Err() != nil {
							return
						}
						logger.Printf("UDP DNS request failed: %v", err)
						reply = failureReply(query)
					}
					if len(reply) > 0 {
						if _, err := udp.WriteTo(reply, addr); err != nil && ctx.Err() == nil {
							logger.Printf("write UDP DNS response: %v", err)
						}
					}
				}()
			default:
				logger.Printf("UDP DNS request rejected: concurrency limit reached")
				if reply := failureReply(query); len(reply) > 0 {
					if _, err := udp.WriteTo(reply, addr); err != nil && ctx.Err() == nil {
						logger.Printf("write UDP DNS rejection: %v", err)
					}
				}
			}
		}
	}()
	go func() {
		for {
			conn, err := tcp.Accept()
			if err != nil {
				errs <- fmt.Errorf("accept TCP DNS: %w", err)
				return
			}
			select {
			case sem <- struct{}{}:
				workers.Add(1)
				go func() {
					defer workers.Done()
					defer func() { <-sem }()
					defer conn.Close()
					serveTCP(ctx, conn, upstream, timeout, logger)
				}()
			default:
				logger.Printf("TCP DNS connection rejected: concurrency limit reached")
				_ = conn.Close()
			}
		}
	}()
	err := <-errs
	stopped := ctx.Err() != nil
	cancel()
	_ = udp.Close()
	_ = tcp.Close()
	<-errs
	workers.Wait()
	logger.flush()
	if stopped && errors.Is(err, net.ErrClosed) {
		return nil
	}
	return err
}

func serveTCP(ctx context.Context, client net.Conn, upstream string, timeout time.Duration, logger *limitedLog) {
	stop := context.AfterFunc(ctx, func() { _ = client.Close() })
	defer stop()
	for {
		if ctx.Err() != nil {
			return
		}
		if err := client.SetDeadline(time.Now().Add(timeout)); err != nil {
			logger.Printf("set TCP DNS deadline: %v", err)
			return
		}
		query, err := readFrame(client)
		if err != nil {
			if !errors.Is(err, io.EOF) && ctx.Err() == nil {
				logger.Printf("read TCP DNS request: %v", err)
			}
			return
		}
		reply, err := exchange(ctx, "tcp", upstream, query, timeout)
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			logger.Printf("TCP DNS request failed: %v", err)
			reply = failureReply(query)
		}
		if len(reply) == 0 {
			return
		}
		if err := writeFrame(client, reply); err != nil {
			if ctx.Err() == nil {
				logger.Printf("write TCP DNS response: %v", err)
			}
			return
		}
	}
}

func exchange(ctx context.Context, network, upstream string, query []byte, timeout time.Duration) ([]byte, error) {
	if len(query) < dnsHeaderSize || query[2]&0x80 != 0 {
		return nil, errors.New("invalid DNS query")
	}
	requestCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	conn, err := (&net.Dialer{}).DialContext(requestCtx, network, upstream)
	if err != nil {
		return nil, fmt.Errorf("connect upstream: %w", err)
	}
	defer conn.Close()
	stop := context.AfterFunc(requestCtx, func() { _ = conn.Close() })
	defer stop()
	if err := conn.SetDeadline(time.Now().Add(timeout)); err != nil {
		return nil, fmt.Errorf("set upstream deadline: %w", err)
	}
	var reply []byte
	if network == "tcp" {
		if err := writeFrame(conn, query); err != nil {
			return nil, fmt.Errorf("write upstream TCP request: %w", err)
		}
		reply, err = readFrame(conn)
	} else {
		if _, err := conn.Write(query); err != nil {
			return nil, fmt.Errorf("write upstream UDP request: %w", err)
		}
		reply = make([]byte, maxDNSMessage)
		var n int
		n, err = conn.Read(reply)
		reply = reply[:n]
	}
	if err != nil {
		return nil, fmt.Errorf("read upstream response: %w", err)
	}
	if len(reply) < dnsHeaderSize || reply[0] != query[0] || reply[1] != query[1] || reply[2]&0x80 == 0 {
		return nil, errors.New("invalid upstream DNS response")
	}
	return reply, nil
}

func failureReply(query []byte) []byte {
	if len(query) < dnsHeaderSize || query[2]&0x80 != 0 {
		return nil
	}
	end := dnsHeaderSize
	for remaining := int(binary.BigEndian.Uint16(query[4:6])); remaining > 0; remaining-- {
		for {
			if end >= len(query) {
				return nil
			}
			length := int(query[end])
			end++
			if length == 0 {
				break
			}
			if length&0xc0 == 0xc0 {
				if end >= len(query) {
					return nil
				}
				end++
				break
			}
			if length&0xc0 != 0 || end+length > len(query) {
				return nil
			}
			end += length
		}
		if end+4 > len(query) {
			return nil
		}
		end += 4
	}
	reply := append([]byte(nil), query[:end]...)
	reply[2] = 0x80 | query[2]&0x79
	reply[3] = 0x82
	clear(reply[6:12])
	return reply
}

func readFrame(r io.Reader) ([]byte, error) {
	var header [2]byte
	if _, err := io.ReadFull(r, header[:]); err != nil {
		return nil, err
	}
	size := int(binary.BigEndian.Uint16(header[:]))
	if size < dnsHeaderSize {
		return nil, errors.New("invalid TCP DNS message length")
	}
	message := make([]byte, size)
	_, err := io.ReadFull(r, message)
	return message, err
}

func writeFrame(w io.Writer, message []byte) error {
	if len(message) < dnsHeaderSize || len(message) > maxDNSMessage {
		return errors.New("invalid TCP DNS message length")
	}
	frame := make([]byte, 2+len(message))
	binary.BigEndian.PutUint16(frame, uint16(len(message)))
	copy(frame[2:], message)
	_, err := io.Copy(w, bytes.NewReader(frame))
	return err
}
