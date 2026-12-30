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
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/eclipse/paho.mqtt.golang/packets"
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

// Regression test for https://github.com/eclipse-paho/paho.mqtt.golang/issues/766.
// Incoming packets carrying the reserved Message ID 0 must terminate the connection
// with a protocol error without delivering messages, completing tokens, persisting
// ID 0, or emitting PUBACK(0)/PUBREC(0)/PUBREL(0)/PUBCOMP(0).
func Test_client_rejectsZeroMessageIDPackets(t *testing.T) {
	cases := []struct {
		name      string
		wire      []byte
		subscribe bool
	}{
		{name: "suback", wire: []byte{0x90, 0x03, 0x00, 0x00, 0x00}, subscribe: true},
		{name: "unsuback", wire: []byte{0xb0, 0x02, 0x00, 0x00}},
		{name: "publish_qos1", wire: []byte{0x32, 0x07, 0x00, 0x01, 'a', 0x00, 0x00, 'h', 'i'}},
		{name: "publish_qos2", wire: []byte{0x34, 0x07, 0x00, 0x01, 'a', 0x00, 0x00, 'h', 'i'}},
		{name: "puback", wire: []byte{0x40, 0x02, 0x00, 0x00}},
		{name: "pubrec", wire: []byte{0x50, 0x02, 0x00, 0x00}},
		{name: "pubrel", wire: []byte{0x62, 0x02, 0x00, 0x00}},
		{name: "pubcomp", wire: []byte{0x70, 0x02, 0x00, 0x00}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			const timeout = 2 * time.Second
			lost := make(chan error, 1)
			brokerDone := make(chan error, 1)
			sendMalformed := make(chan struct{})
			receivedMsg := make(chan Message, 1)
			store := NewMemoryStore()

			opts := NewClientOptions().AddBroker("tcp://unused:1883").
				SetProtocolVersion(4).
				SetAutoReconnect(false).
				SetKeepAlive(0).
				SetConnectTimeout(timeout).
				SetStore(store).
				SetDefaultPublishHandler(func(_ Client, m Message) {
					receivedMsg <- m
				}).
				SetConnectionLostHandler(func(_ Client, err error) {
					lost <- err
				})

			opts.SetCustomOpenConnectionFn(func(_ *url.URL, _ ClientOptions) (net.Conn, error) {
				clientConn, brokerConn := net.Pipe()
				t.Cleanup(func() { clientConn.Close(); brokerConn.Close() })
				go func() {
					brokerDone <- func() error {
						defer brokerConn.Close()
						if err := brokerConn.SetDeadline(time.Now().Add(timeout)); err != nil {
							return err
						}
						pkt, err := packets.ReadPacket(brokerConn)
						if err != nil {
							return err
						}
						if _, ok := pkt.(*packets.ConnectPacket); !ok {
							return fmt.Errorf("expected CONNECT, got %T", pkt)
						}
						connack := packets.NewControlPacket(packets.Connack).(*packets.ConnackPacket)
						if err := connack.Write(brokerConn); err != nil {
							return err
						}
						if tc.subscribe {
							pkt, err = packets.ReadPacket(brokerConn)
							if err != nil {
								return err
							}
							if _, ok := pkt.(*packets.SubscribePacket); !ok {
								return fmt.Errorf("expected SUBSCRIBE, got %T", pkt)
							}
						} else {
							<-sendMalformed
						}
						if _, err := brokerConn.Write(tc.wire); err != nil {
							return err
						}
						// Client must close the connection without writing any response packet.
						buf := make([]byte, 64)
						n, err := brokerConn.Read(buf)
						if n > 0 {
							return fmt.Errorf("client unexpectedly wrote %d bytes (%x) in response to MessageID 0 packet", n, buf[:n])
						}
						if !errors.Is(err, io.EOF) {
							return fmt.Errorf("expected EOF after malformed packet, got %v", err)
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

			var subToken *SubscribeToken
			if tc.subscribe {
				subToken = c.Subscribe("a", 1, nil).(*SubscribeToken)
			} else {
				close(sendMalformed)
			}

			select {
			case err := <-lost:
				if !errors.Is(err, packets.ErrInvalidMessageID) {
					t.Fatalf("connection lost error = %v, want packets.ErrInvalidMessageID", err)
				}
			case <-time.After(timeout):
				t.Fatal("client did not close connection after receiving MessageID 0 packet")
			}

			if subToken != nil {
				if !subToken.WaitTimeout(timeout) {
					t.Fatal("subscribe token did not fail after connection loss")
				}
				if subToken.Error() == nil {
					t.Fatal("subscribe token unexpectedly succeeded on SUBACK(0)")
				}
				if len(subToken.Result()) != 0 {
					t.Fatalf("subscribe token populated results on SUBACK(0): %v", subToken.Result())
				}
			}

			select {
			case m := <-receivedMsg:
				t.Fatalf("message handler unexpectedly invoked for MessageID 0 packet: %+v", m)
			default:
			}

			for _, key := range store.All() {
				if key == "i.0" || key == "o.0" {
					t.Fatalf("store persisted MessageID 0 under key %q", key)
				}
			}

			select {
			case err := <-brokerDone:
				if err != nil {
					t.Fatal(err)
				}
			case <-time.After(timeout):
				t.Fatal("broker goroutine did not finish")
			}
		})
	}
}
