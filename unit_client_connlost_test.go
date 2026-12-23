/*
 * Copyright (c) 2021 IBM Corp and others.
 *
 * All rights reserved. This program and the accompanying materials
 * are made available under the terms of the Eclipse Public License v2.0
 * and Eclipse Distribution License v1.0 which accompany this distribution.
 *
 * The Eclipse Public License is available at
 *    https://www.eclipse.org/legal/epl-2.0/
 * and the Eclipse Distribution License is available at
 *   http://www.eclipse.org/org/documents/edl-v10.php.
 *
 * Contributors:
 *    Seth Hoenig
 *    Allan Stockdill-Mander
 *    Mike Robertson
 */

package mqtt

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/eclipse/paho.mqtt.golang/packets"
	"github.com/gorilla/websocket"
)

// syncBuffer is a goroutine-safe buffer. internalConnLost performs its work (and
// logging) across several goroutines, so the test needs synchronised access to
// the captured log output.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// Test_internalConnLost_NoBugLogWhenAutoReconnectDisabled is a regression test for
// https://github.com/eclipse-paho/paho.mqtt.golang/issues/697.
//
// When AutoReconnect is disabled, ConnectionLost is called with willReconnect=false
// and so the connection-lost handler legitimately returns a nil reconnect function.
// internalConnLost previously logged "BUG BUG BUG reconnection function is nil" in
// this case, even though it is the expected behaviour. This test ensures that log is
// not emitted when no reconnect was ever expected.
func Test_internalConnLost_NoBugLogWhenAutoReconnectDisabled(t *testing.T) {
	logBuf := &syncBuffer{}
	logger := slog.New(slog.NewTextHandler(logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))

	opts := NewClientOptions().
		SetAutoReconnect(false).
		SetCleanSession(true).
		SetConnectionLostHandler(nil). // keep the test isolated from the default handler
		SetLogger(logger)
	c := NewClient(opts).(*client)

	// Place the client in a state that mimics an active connection so that
	// internalConnLost runs to completion rather than exiting early (it returns
	// immediately when c.conn is nil).
	netClient, netServer := net.Pipe()
	defer netClient.Close()
	defer netServer.Close()
	c.conn = netClient
	c.stop = make(chan struct{})
	c.commsStopped = make(chan struct{})
	close(c.commsStopped) // comms are already stopped so stopCommsWorkers can finish immediately
	c.status.forceConnectionStatus(connected)

	c.internalConnLost(errors.New("simulated connection loss"))

	// internalConnLost completes asynchronously. "internalConnLost complete" is the
	// final log line, emitted after the spurious-bug check, so it is a reliable
	// signal that the whole flow has run.
	deadline := time.Now().Add(2 * time.Second)
	for !strings.Contains(logBuf.String(), "internalConnLost complete") {
		if time.Now().After(deadline) {
			t.Fatalf("internalConnLost did not complete in time; log so far:\n%s", logBuf.String())
		}
		time.Sleep(time.Millisecond)
	}

	if got := logBuf.String(); strings.Contains(got, "BUG BUG BUG") {
		t.Fatalf("spurious bug log emitted when AutoReconnect is disabled:\n%s", got)
	}
}

// A refusal is valid for every supported protocol, while invalid return codes
// must close the connection without leaving partial subscription results.
func Test_client_subackReturnCodes(t *testing.T) {
	// Protocol 0 exercises the default connection's fallback from version 4 to 3.
	for _, protocolVersion := range []uint{3, 4, 0x83, 0x84, 0} {
		for _, malformed := range []bool{false, true} {
			t.Run(fmt.Sprintf("protocol_%02x/malformed_%t", protocolVersion, malformed), func(t *testing.T) {
				const timeout = 2 * time.Second
				lost := make(chan error, 1)
				brokerDone := make(chan error, 2)
				opts := NewClientOptions().AddBroker("tcp://unused:1883").
					SetAutoReconnect(false).SetKeepAlive(0).SetConnectTimeout(timeout).
					SetConnectionLostHandler(func(_ Client, err error) { lost <- err })
				if protocolVersion != 0 {
					opts.SetProtocolVersion(protocolVersion)
				}
				attempt := 0
				opts.SetCustomOpenConnectionFn(func(_ *url.URL, _ ClientOptions) (net.Conn, error) {
					clientConn, brokerConn := net.Pipe()
					t.Cleanup(func() { clientConn.Close(); brokerConn.Close() })
					reject := protocolVersion == 0 && attempt == 0
					wantVersion := byte(protocolVersion)
					if protocolVersion == 0 {
						wantVersion = 4
						if attempt > 0 {
							wantVersion = 3
						}
					}
					attempt++
					go func() {
						brokerDone <- func() error {
							defer brokerConn.Close()
							if err := brokerConn.SetDeadline(time.Now().Add(timeout)); err != nil {
								return err
							}
							packet, err := packets.ReadPacket(brokerConn)
							if err != nil {
								return err
							}
							connect, ok := packet.(*packets.ConnectPacket)
							if !ok || connect.ProtocolVersion != wantVersion {
								return fmt.Errorf("expected CONNECT version %d, got %v", wantVersion, packet)
							}
							connack := packets.NewControlPacket(packets.Connack).(*packets.ConnackPacket)
							if reject {
								connack.ReturnCode = packets.ErrRefusedBadProtocolVersion
							}
							if err := connack.Write(brokerConn); err != nil || reject {
								return err
							}
							packet, err = packets.ReadPacket(brokerConn)
							if err != nil {
								return err
							}
							subscribe, ok := packet.(*packets.SubscribePacket)
							if !ok {
								return fmt.Errorf("expected SUBSCRIBE, got %v", packet)
							}
							suback := packets.NewControlPacket(packets.Suback).(*packets.SubackPacket)
							suback.MessageID = subscribe.MessageID
							suback.ReturnCodes = []byte{0x80, 0x80}
							if malformed {
								suback.ReturnCodes = []byte{0, 0xfe}
							}
							if err := suback.Write(brokerConn); err != nil {
								return err
							}
							packet, err = packets.ReadPacket(brokerConn)
							if malformed {
								if !errors.Is(err, io.EOF) {
									return fmt.Errorf("expected client to close malformed connection, got packet %v, error %v", packet, err)
								}
								return nil
							}
							if _, ok := packet.(*packets.DisconnectPacket); !ok || err != nil {
								return fmt.Errorf("expected DISCONNECT after valid SUBACK, got packet %v, error %v", packet, err)
							}
							return nil
						}()
					}()
					return clientConn, nil
				})
				c := NewClient(opts).(*client)
				defer c.Disconnect(100)
				if token := c.Connect(); !token.WaitTimeout(timeout) || token.Error() != nil {
					t.Fatalf("connect failed: %v", token.Error())
				}
				token := c.SubscribeMultiple(map[string]byte{"topic/a": 0, "topic/b": 0}, nil).(*SubscribeToken)
				if !token.WaitTimeout(timeout) {
					t.Fatal("SUBSCRIBE token did not complete")
				}
				if malformed {
					if token.Error() == nil {
						t.Fatal("expected subscription failure after malformed SUBACK")
					}
					if len(token.Result()) != 0 {
						t.Fatalf("malformed SUBACK populated results: %v", token.Result())
					}
					select {
					case err := <-lost:
						if !errors.Is(err, ErrMalformedSuback) {
							t.Fatalf("connection lost with unexpected error: %v", err)
						}
					case <-time.After(timeout):
						t.Fatal("malformed SUBACK did not close the connection")
					}
					if _, ok := c.getToken(token.messageID).(*DummyToken); !ok {
						t.Fatal("malformed SUBACK did not release its message ID")
					}
				} else {
					if token.Error() != nil || len(token.Result()) != 2 || token.Result()["topic/a"] != 0x80 || token.Result()["topic/b"] != 0x80 {
						t.Fatalf("expected valid subscription refusal, got results %v, error %v", token.Result(), token.Error())
					}
					if !c.IsConnected() {
						t.Fatal("valid SUBACK closed the connection")
					}
					c.Disconnect(1000)
				}
				for i := 0; i < attempt; i++ {
					select {
					case err := <-brokerDone:
						if err != nil {
							t.Fatal(err)
						}
					case <-time.After(timeout):
						t.Fatal("broker did not finish")
					}
				}
			})
		}
	}
}

// Regression test for https://github.com/eclipse-paho/paho.mqtt.golang/issues/816.
// While a client-initiated disconnect is in progress the connection closing under the
// comms goroutines is expected, so none of it may be logged at error level.
func Test_cleanDisconnectLogsNoErrors(t *testing.T) {
	logBuf := &syncBuffer{}
	logger := slog.New(slog.NewTextHandler(logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))
	c := NewClient(NewClientOptions().SetLogger(logger)).(*client)
	c.status.forceConnectionStatus(disconnecting)

	c.internalConnLost(errors.New("simulated connection loss"))
	c.logCommsError("Connect comms goroutine - error triggered", io.EOF)
	logWriteError(logger, "outgoing oboundp reporting error", fmt.Errorf("write tcp: %w", net.ErrClosed))

	got := logBuf.String()
	if strings.Contains(got, "level=ERROR") {
		t.Fatalf("error level record logged during a clean disconnect:\n%s", got)
	}
	if !strings.Contains(got, "error=EOF") {
		t.Fatalf("comms error not logged with an error attribute:\n%s", got)
	}
}

// Errors outside a disconnect and writes that fail for another reason are still errors.
func Test_commsErrorsStillLoggedAtError(t *testing.T) {
	logBuf := &syncBuffer{}
	logger := slog.New(slog.NewTextHandler(logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))
	c := NewClient(NewClientOptions().SetLogger(logger)).(*client)
	c.status.forceConnectionStatus(connected)

	c.logCommsError("Connect comms goroutine - error triggered", io.EOF)
	logWriteError(logger, "outgoing oboundp reporting error", errors.New("broken pipe"))

	got := logBuf.String()
	if n := strings.Count(got, "level=ERROR"); n != 2 {
		t.Fatalf("want 2 error records, got %d:\n%s", n, got)
	}
}

// Follow-up to #816: the PUBREL and PUBCOMP that answer incoming QoS 2 packets are written by the
// oboundFromIncoming branch of the outgoing worker, which must also treat a closed connection as expected.
func Test_outgoingFromIncomingClosedConnLogsNoError(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	accepted := make(chan net.Conn, 1)
	go func() {
		if sc, aerr := ln.Accept(); aerr == nil {
			accepted <- sc
		}
	}()
	conn, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer (<-accepted).Close()
	_ = conn.Close() // closed under the worker, as happens during a clean Disconnect

	logBuf := &syncBuffer{}
	logger := slog.New(slog.NewTextHandler(logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))
	oboundp := make(chan *PacketAndToken)
	obound := make(chan *PacketAndToken)
	fromIncoming := make(chan *PacketAndToken, 1)
	errChan := startOutgoingComms(conn, &testCommsFns{}, oboundp, obound, fromIncoming, logger)

	fromIncoming <- &PacketAndToken{p: packets.NewControlPacket(packets.Pubrel), t: newToken(packets.Pubrel)}
	select {
	case <-errChan:
	case <-time.After(5 * time.Second):
		t.Fatal("no error reported for the write to a closed connection")
	}
	close(oboundp)
	close(obound)
	close(fromIncoming)
	for range errChan {
	}

	got := logBuf.String()
	if !strings.Contains(got, "oboundFromIncoming reporting error") {
		t.Fatalf("write error was not logged:\n%s", got)
	}
	if strings.Contains(got, "level=ERROR") {
		t.Fatalf("closed connection logged at error level:\n%s", got)
	}
}

// Only the connection closing is expected during a disconnect; a protocol error is still an error.
func Test_logCommsErrorKeepsProtocolErrorsAtError(t *testing.T) {
	logBuf := &syncBuffer{}
	logger := slog.New(slog.NewTextHandler(logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))
	c := NewClient(NewClientOptions().SetLogger(logger)).(*client)
	c.status.forceConnectionStatus(disconnecting)

	c.logCommsError("closed", fmt.Errorf("read: %w", net.ErrClosed))
	c.logCommsError("eof", io.EOF)
	if strings.Contains(logBuf.String(), "level=ERROR") {
		t.Fatalf("connection closure logged at error level:\n%s", logBuf.String())
	}
	c.logCommsError("too large", fmt.Errorf("%w: remaining length 99 exceeds limit 10", packets.ErrPacketTooLarge))
	if n := strings.Count(logBuf.String(), "level=ERROR"); n != 1 {
		t.Fatalf("want the packet size error at error level, got %d error records:\n%s", n, logBuf.String())
	}
}

// The comms goroutines report the error returned by ReadPacket, so use real ones: a malformed packet that was received
// in full is a protocol error although it wraps io.ErrUnexpectedEOF, a connection cut mid-packet is not.
func Test_logCommsErrorMalformedPacketDuringDisconnect(t *testing.T) {
	for _, tt := range []struct {
		name  string
		wire  []byte
		level string
	}{
		{name: "malformed puback", wire: []byte{0x40, 0x01, 0x02}, level: "level=ERROR"},
		{name: "empty puback", wire: []byte{0x40, 0x00}, level: "level=ERROR"},
		{name: "cut mid-packet", wire: []byte{0x40, 0x02, 0x00}, level: "level=DEBUG"},
		{name: "closed between packets", wire: nil, level: "level=DEBUG"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			_, err := packets.ReadPacket(bytes.NewReader(tt.wire))
			if err == nil {
				t.Fatal("expected an error")
			}
			if got := commsErrorWhileDisconnecting(err); !strings.Contains(got, tt.level) {
				t.Fatalf("want %s for %v, got:\n%s", tt.level, err, got)
			}
		})
	}
}

// Reads from, and then writes to, a real websocket that the server closes in different ways.
func Test_logCommsErrorWebsocketCloseDuringDisconnect(t *testing.T) {
	for _, tt := range []struct {
		name  string
		code  int // 0 drops the connection without a close frame
		level string
	}{
		{name: "normal closure", code: websocket.CloseNormalClosure, level: "level=DEBUG"},
		{name: "going away", code: websocket.CloseGoingAway, level: "level=DEBUG"},
		{name: "no status", code: websocket.CloseNoStatusReceived, level: "level=DEBUG"},
		{name: "dropped", code: 0, level: "level=DEBUG"},
		{name: "protocol error", code: websocket.CloseProtocolError, level: "level=ERROR"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			release := make(chan struct{})
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				ws, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
				if err != nil {
					return
				}
				defer ws.Close()
				if tt.code != 0 {
					_ = ws.WriteMessage(websocket.CloseMessage, websocket.FormatCloseMessage(tt.code, ""))
					<-release // keep the connection open so that only the close frame is seen
				}
			}))
			defer srv.Close()
			defer close(release)

			conn, err := NewWebsocket("ws"+strings.TrimPrefix(srv.URL, "http"), nil, 5*time.Second, nil, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()

			_, err = packets.ReadPacket(conn)
			if err == nil {
				t.Fatal("expected an error")
			}
			if got := commsErrorWhileDisconnecting(err); !strings.Contains(got, tt.level) {
				t.Fatalf("want %s for %v, got:\n%s", tt.level, err, got)
			}
			if tt.code == 0 {
				return
			}

			// The close frame has been answered, so a late acknowledgement can no longer be written.
			err = packets.NewControlPacket(packets.Puback).Write(conn)
			if !errors.Is(err, websocket.ErrCloseSent) {
				t.Fatalf("want websocket.ErrCloseSent, got %v", err)
			}
			logBuf := &syncBuffer{}
			logWriteError(slog.New(slog.NewTextHandler(logBuf, &slog.HandlerOptions{Level: slog.LevelDebug})), "write", err)
			if got := logBuf.String() + commsErrorWhileDisconnecting(err); strings.Contains(got, "level=ERROR") {
				t.Fatalf("write to a closed websocket logged at error level:\n%s", got)
			}
		})
	}
}

// commsErrorWhileDisconnecting returns what logCommsError logs for err during a clean disconnect.
func commsErrorWhileDisconnecting(err error) string {
	logBuf := &syncBuffer{}
	c := NewClient(NewClientOptions().SetLogger(slog.New(slog.NewTextHandler(logBuf, &slog.HandlerOptions{Level: slog.LevelDebug})))).(*client)
	c.status.forceConnectionStatus(disconnecting)
	c.logCommsError("comms", err)
	return logBuf.String()
}
