/*
 * Copyright (c) 2026 IBM Corp and others.
 *
 * All rights reserved. This program and the accompanying materials
 * are made available under the terms of the Eclipse Public License v2.0
 * and Eclipse Distribution License v1.0 which accompany this distribution.
 *
 * The Eclipse Public License is available at
 *    https://www.eclipse.org/legal/epl-2.0/
 * and the Eclipse Distribution License is available at
 *   http://www.eclipse.org/org/documents/edl-v10.php.
 */

package mqtt

import (
	"bytes"
	"errors"
	"io"
	"reflect"
	"testing"
	"time"

	"github.com/eclipse/paho.mqtt.golang/packets"
)

func Test_connectMQTT_rejectsOversizedConnack(t *testing.T) {
	// The broker response advertises a two-byte body but does not send it. A
	// one-byte limit must reject the packet before attempting to read the body.
	conn := bytes.NewBuffer([]byte{0x20, 0x02})
	connectPacket := packets.NewControlPacket(packets.Connect).(*packets.ConnectPacket)
	connectPacket.ClientIdentifier = "test"

	_, _, err := connectMQTT(conn, connectPacket, 4, noopSLogger, 1)
	if !errors.Is(err, packets.ErrPacketTooLarge) {
		t.Fatalf("expected ErrPacketTooLarge, got %v", err)
	}
}

func Test_connectMQTT_emptyClientIDNeedsCleanSession(t *testing.T) {
	for _, protocolVersion := range []uint{3, 4} {
		// Empty ClientId with CleanSession=false: rejected, nothing written.
		var out bytes.Buffer
		cp := packets.NewControlPacket(packets.Connect).(*packets.ConnectPacket)
		cp.CleanSession = false
		rc, sessionPresent, err := connectMQTT(&out, cp, protocolVersion, noopSLogger, 0)
		if err != nil || rc != packets.ErrRefusedIDRejected || sessionPresent {
			t.Fatalf("v%d: got rc=%d sessionPresent=%v err=%v, want ErrRefusedIDRejected", protocolVersion, rc, sessionPresent, err)
		}
		if out.Len() != 0 {
			t.Fatalf("v%d: invalid CONNECT packet was written (%d bytes)", protocolVersion, out.Len())
		}

		// Empty ClientId with CleanSession=true is valid and is sent.
		conn := &bytes.Buffer{}
		cp = packets.NewControlPacket(packets.Connect).(*packets.ConnectPacket)
		cp.CleanSession = true
		connack := packets.NewControlPacket(packets.Connack).(*packets.ConnackPacket)
		var reply bytes.Buffer
		if err := connack.Write(&reply); err != nil {
			t.Fatal(err)
		}
		rw := struct {
			io.Reader
			io.Writer
		}{&reply, conn}
		rc, _, err = connectMQTT(rw, cp, protocolVersion, noopSLogger, 0)
		if err != nil || rc != packets.Accepted {
			t.Fatalf("v%d: CleanSession=true: got rc=%d err=%v, want Accepted", protocolVersion, rc, err)
		}
		if conn.Len() == 0 {
			t.Fatalf("v%d: CONNECT packet was not written", protocolVersion)
		}
	}
}

func Test_startIncomingComms_rejectsOversizedPacket(t *testing.T) {
	conn := bytes.NewBuffer([]byte{0x30, 0xff, 0xff, 0xff, 0x7f})
	inboundFromStore := make(chan packets.ControlPacket)
	close(inboundFromStore)

	output := startIncomingComms(
		conn,
		&testCommsFns{maxIncomingPacketSize: 1024},
		inboundFromStore,
		noopSLogger,
	)

	select {
	case result := <-output:
		if !errors.Is(result.err, packets.ErrPacketTooLarge) {
			t.Fatalf("expected ErrPacketTooLarge, got %v", result.err)
		}
	case <-time.After(time.Second):
		t.Fatal("startIncomingComms did not report the oversized packet")
	}
}

func Test_connectMQTT_connackFlags(t *testing.T) {
	for _, tt := range []struct {
		version uint
		wantErr error
	}{
		{version: 3},
		{version: 4, wantErr: packets.ErrInvalidFixedHeaderFlags},
		{version: 0x83},
		{version: 0x84, wantErr: packets.ErrInvalidFixedHeaderFlags},
	} {
		cp := packets.NewControlPacket(packets.Connect).(*packets.ConnectPacket)
		cp.CleanSession = true
		rw := struct {
			io.Reader
			io.Writer
		}{bytes.NewReader([]byte{0x21, 0x02, 0x00, 0x00}), io.Discard}
		if _, _, err := connectMQTT(rw, cp, tt.version, noopSLogger, 0); !errors.Is(err, tt.wantErr) {
			t.Errorf("version %#x: error = %v, want %v", tt.version, err, tt.wantErr)
		}
	}
}

func Test_startIncomingComms_rejectsInvalidFlags(t *testing.T) {
	// A PUBREL with DUP set is a valid resend in MQTT 3.1 but malformed in 3.1.1.
	for _, tt := range []struct {
		version byte
		wantErr error
	}{
		{version: 3},
		{version: 4, wantErr: packets.ErrInvalidFixedHeaderFlags},
	} {
		inboundFromStore := make(chan packets.ControlPacket)
		close(inboundFromStore)
		output := startIncomingComms(
			bytes.NewReader([]byte{0x6a, 0x02, 0x00, 0x01}),
			&testCommsFns{protocolVersion: tt.version},
			inboundFromStore,
			noopSLogger,
		)
		result := <-output
		if !errors.Is(result.err, tt.wantErr) {
			t.Errorf("version %d: error = %v, want %v", tt.version, result.err, tt.wantErr)
		}
		if acknowledged := result.outbound != nil; acknowledged != (tt.wantErr == nil) {
			t.Errorf("version %d: acknowledged = %v", tt.version, acknowledged)
		}
		for range output { // wait for the reader to finish
		}
	}
}

// The decoder validates SUBACK values; the handler checks the number of results
// against the original subscription before publishing them.
func Test_startIncomingComms_subackReturnCodes(t *testing.T) {
	const messageID = 1
	for _, tc := range []struct {
		name          string
		subs          []string
		returnCodes   []byte
		expectedError bool
	}{
		{name: "qos0", subs: []string{"topic/a"}, returnCodes: []byte{0}},
		{name: "qos1", subs: []string{"topic/a"}, returnCodes: []byte{1}},
		{name: "qos2", subs: []string{"topic/a"}, returnCodes: []byte{2}},
		{name: "denied", subs: []string{"topic/a"}, returnCodes: []byte{0x80}},
		{name: "multiple", subs: []string{"topic/a", "topic/b"}, returnCodes: []byte{0, 0}},
		{name: "mixed_valid", subs: []string{"topic/a", "topic/b", "topic/c", "topic/d"}, returnCodes: []byte{0, 1, 2, 0x80}},
		{name: "too_many", subs: []string{"topic/a"}, returnCodes: []byte{0, 1}, expectedError: true},
		{name: "too_few", subs: []string{"topic/a", "topic/b"}, returnCodes: []byte{0}, expectedError: true},
		{name: "empty", subs: []string{"topic/a"}, returnCodes: []byte{}, expectedError: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			token := newToken(packets.Subscribe).(*SubscribeToken)
			token.subs = tc.subs
			suback := packets.NewControlPacket(packets.Suback).(*packets.SubackPacket)
			suback.MessageID = messageID
			suback.ReturnCodes = tc.returnCodes
			var conn bytes.Buffer
			if err := suback.Write(&conn); err != nil {
				t.Fatalf("failed to write suback: %v", err)
			}
			inboundFromStore := make(chan packets.ControlPacket)
			close(inboundFromStore)
			comms := &testCommsFns{token: token}
			output := startIncomingComms(&conn, comms, inboundFromStore, noopSLogger)
			select {
			case <-token.Done():
			case <-time.After(time.Second):
				t.Fatal("subscribe token was not completed")
			}

			var received []incomingComms
		drainOutput:
			for {
				select {
				case msg, ok := <-output:
					if !ok {
						break drainOutput
					}
					received = append(received, msg)
				case <-time.After(time.Second):
					t.Fatal("startIncomingComms did not complete")
				}
			}
			if !reflect.DeepEqual(comms.freedIDs, []uint16{messageID}) {
				t.Errorf("expected message ID to be freed once, got %v", comms.freedIDs)
			}
			if tc.expectedError {
				malformedSubackErrors := 0
				for _, msg := range received {
					if errors.Is(msg.err, ErrMalformedSuback) {
						malformedSubackErrors++
					}
				}
				if malformedSubackErrors != 1 || !errors.Is(token.Error(), ErrMalformedSuback) {
					t.Errorf("expected one malformed error and token error; got %v, %v", received, token.Error())
				}
				if len(token.Result()) != 0 {
					t.Errorf("malformed SUBACK populated results: %v", token.Result())
				}
			} else {
				if len(received) != 1 || !errors.Is(received[0].err, io.EOF) {
					t.Errorf("expected normal closure, got %v", received)
				}
				if token.Error() != nil {
					t.Errorf("expected successful SUBACK, got %v", token.Error())
				}
				want := make(map[string]byte, len(tc.subs))
				for i, topic := range tc.subs {
					want[topic] = tc.returnCodes[i]
				}
				if !reflect.DeepEqual(token.Result(), want) {
					t.Errorf("expected results %v, got %v", want, token.Result())
				}
			}
		})
	}
}

// testCommsFns is a basic implementation of commsFns for use with startIncomingComms
type testCommsFns struct {
	token                 tokenCompletor
	maxIncomingPacketSize uint32
	protocolVersion       byte
	freedIDs              []uint16
}

func (c *testCommsFns) getToken(uint16) tokenCompletor {
	return c.token
}

func (c *testCommsFns) freeID(id uint16) {
	c.freedIDs = append(c.freedIDs, id)
}

func (c *testCommsFns) UpdateLastReceived() {}

func (c *testCommsFns) UpdateLastSent() {}

func (c *testCommsFns) getWriteTimeOut() time.Duration {
	return 0
}

func (c *testCommsFns) getMaxIncomingPacketSize() uint32 {
	return c.maxIncomingPacketSize
}

func (c *testCommsFns) getProtocolVersion() byte {
	return c.protocolVersion
}

func (c *testCommsFns) persistOutbound(packets.ControlPacket) {}

func (c *testCommsFns) persistInbound(packets.ControlPacket) {}

func (c *testCommsFns) pingRespReceived() {}
