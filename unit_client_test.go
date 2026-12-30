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
	"errors"
	"fmt"
	"log"
	"log/slog"
	"net"
	"net/http"
	_ "net/http/pprof"
	"net/url"
	"testing"
	"time"

	"github.com/eclipse/paho.mqtt.golang/packets"
)

func init() {
	// Logging is off by default as this makes things simpler when you just want to confirm that tests pass
	// DEBUG = log.New(os.Stderr, "DEBUG    ", log.Ltime)
	// WARN = log.New(os.Stderr, "WARNING  ", log.Ltime)
	// CRITICAL = log.New(os.Stderr, "CRITICAL ", log.Ltime)
	// ERROR = log.New(os.Stderr, "ERROR    ", log.Ltime)

	go func() {
		log.Println(http.ListenAndServe("localhost:6060", nil))
	}()
}

func Test_NewClient_simple(t *testing.T) {
	ops := NewClientOptions().SetClientID("foo").AddBroker("tcp://10.10.0.1:1883")
	c := NewClient(ops).(*client)

	if c == nil {
		t.Fatalf("ops is nil")
	}

	if c.options.ClientID != "foo" {
		t.Fatalf("bad client id")
	}

	if c.options.Servers[0].Scheme != "tcp" {
		t.Fatalf("bad server scheme")
	}

	if c.options.Servers[0].Host != "10.10.0.1:1883" {
		t.Fatalf("bad server host")
	}
}

func Test_NewClient_nilLogger(t *testing.T) {
	for _, opts := range []*ClientOptions{{ClientID: "foo"}, NewClientOptions().SetLogger(nil)} {
		c := NewClient(opts).(*client)
		if !c.logger.Enabled(t.Context(), slog.LevelDebug) {
			t.Error("default logger must allow debug records through to the legacy logger")
		}
		if opts.Logger != nil {
			t.Error("NewClient modified the caller's logger")
		}
	}
}

func Test_NewClient_optionsReader(t *testing.T) {
	ops := NewClientOptions().SetClientID("foo").AddBroker("tcp://10.10.0.1:1883").SetMaxIncomingPacketSize(4096)
	c := NewClient(ops).(*client)

	if c == nil {
		t.Fatalf("ops is nil")
	}

	rOps := c.OptionsReader()
	cid := rOps.ClientID()

	if cid != "foo" {
		t.Fatalf("unable to read client ID")
	}

	servers := rOps.Servers()
	broker := servers[0]
	if broker.Hostname() != "10.10.0.1" {
		t.Fatalf("unable to read hostname")
	}
	if rOps.MaxIncomingPacketSize() != 4096 {
		t.Fatalf("unable to read maximum incoming packet size")
	}

}

func Test_isConnection(t *testing.T) {
	ops := NewClientOptions()
	c := NewClient(ops)

	c.(*client).status.forceConnectionStatus(connected)
	if !c.IsConnectionOpen() {
		t.Fail()
	}
}

func Test_isConnectionOpenNegative(t *testing.T) {
	ops := NewClientOptions()
	c := NewClient(ops)

	c.(*client).status.forceConnectionStatus(reconnecting)
	if c.IsConnectionOpen() {
		t.Fail()
	}
	c.(*client).status.forceConnectionStatus(connecting)
	if c.IsConnectionOpen() {
		t.Fail()
	}
	c.(*client).status.forceConnectionStatus(disconnected)
	if c.IsConnectionOpen() {
		t.Fail()
	}
}

// Test_PublishQoS0NotConnected checks that the token returned when publishing a QoS 0 message, whilst the connection
// is not up but IsConnected() returns true, completes (QoS 0 messages are not stored, so nothing else would
// complete the token). See issue #798.
func Test_PublishQoS0NotConnected(t *testing.T) {
	tests := []struct {
		name  string
		setup func(*testing.T, *ClientOptions, *client)
	}{
		{
			name: "connecting with ConnectRetry",
			setup: func(t *testing.T, o *ClientOptions, c *client) {
				o.SetConnectRetry(true)
				c.status.forceConnectionStatus(connecting)
			},
		},
		{
			name: "disconnecting with reconnect planned",
			setup: func(t *testing.T, o *ClientOptions, c *client) {
				o.SetAutoReconnect(true)
				c.status.forceConnectionStatus(connected)
				if _, err := c.status.ConnectionLost(true); err != nil {
					t.Fatalf("ConnectionLost returned unexpected error: %v", err)
				}
			},
		},
		{
			name: "reconnecting",
			setup: func(t *testing.T, o *ClientOptions, c *client) {
				o.SetAutoReconnect(true)
				c.status.forceConnectionStatus(reconnecting)
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ops := NewClientOptions()
			ops.SetWriteTimeout(time.Second) // Avoid a long wait should the message be passed to obound
			c := NewClient(ops).(*client)
			tt.setup(t, &c.options, c)
			if !c.IsConnected() {
				t.Fatalf("expected IsConnected() to return true")
			}

			token := c.Publish("test/topic", 0, false, "payload")
			if !token.WaitTimeout(5 * time.Second) {
				t.Fatalf("QoS 0 publish token did not complete")
			}
			if token.Error() != nil {
				t.Fatalf("unexpected error: %v", token.Error())
			}
		})
	}
}

func Test_attemptConnection_connackReturnCodes(t *testing.T) {
	for _, tc := range []struct {
		rc   byte
		want error
	}{
		{packets.Accepted, nil},
		{packets.ErrRefusedNotAuthorised, packets.ErrorRefusedNotAuthorised},
		{0x06, packets.ErrorProtocolViolation},
		{packets.ErrNetworkError, packets.ErrorProtocolViolation},
		{packets.ErrProtocolViolation, packets.ErrorProtocolViolation},
	} {
		t.Run(fmt.Sprintf("rc_%02x", tc.rc), func(t *testing.T) {
			const timeout = 2 * time.Second
			brokerDone := make(chan error, 1)
			opts := NewClientOptions().AddBroker("tcp://unused:1883").
				SetProtocolVersion(4).SetConnectTimeout(timeout)
			opts.SetCustomOpenConnectionFn(func(_ *url.URL, _ ClientOptions) (net.Conn, error) {
				clientConn, brokerConn := net.Pipe()
				t.Cleanup(func() { clientConn.Close(); brokerConn.Close() })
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
						if _, ok := packet.(*packets.ConnectPacket); !ok {
							return fmt.Errorf("expected CONNECT, got %v", packet)
						}
						connack := packets.NewControlPacket(packets.Connack).(*packets.ConnackPacket)
						connack.ReturnCode = tc.rc
						return connack.Write(brokerConn)
					}()
				}()
				return clientConn, nil
			})
			c := NewClient(opts).(*client)
			_, rc, _, err := c.attemptConnection(false, 0)
			if err := <-brokerDone; err != nil {
				t.Fatalf("broker: %v", err)
			}
			if rc != tc.rc || !errors.Is(err, tc.want) {
				t.Errorf("got rc=0x%02x err=%v, want rc=0x%02x err=%v", rc, err, tc.rc, tc.want)
			}
		})
	}
}
