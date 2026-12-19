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

func (c *testCommsFns) persistOutbound(packets.ControlPacket) {}

func (c *testCommsFns) persistInbound(packets.ControlPacket) {}

func (c *testCommsFns) pubrecSent(uint16) bool { return false }

func (c *testCommsFns) pingRespReceived() {}

// Test_startIncomingComms_duplicateQoS2Publish - Issue 791 - a QoS 2 PUBLISH that is resent (DUP set) after PUBREC
// has been sent must not be passed to the application again; PUBREC is resent instead.
func Test_startIncomingComms_duplicateQoS2Publish(t *testing.T) {
	const messageID = 9
	newPublish := func(dup bool) *packets.PublishPacket {
		p := packets.NewControlPacket(packets.Publish).(*packets.PublishPacket)
		p.Qos, p.Dup, p.MessageID = 2, dup, messageID
		p.TopicName, p.Payload = "qos2/topic", []byte("payload")
		return p
	}

	tests := []struct {
		name        string
		acked       bool // the application has acknowledged the first copy (so PUBREC has been sent)
		dup         bool // DUP flag on the copy received
		wantDeliver bool
	}{
		{name: "resent after pubrec", acked: true, dup: true, wantDeliver: false},
		{name: "resent before pubrec", acked: false, dup: true, wantDeliver: true},
		{name: "no dup flag after pubrec", acked: true, dup: false, wantDeliver: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			c := NewClient(NewClientOptions()).(*client)
			c.persist.Open()
			defer c.persist.Close()

			// First copy has been received (and stored) and passed to the application
			first := newPublish(false)
			c.persistInbound(first)
			if tc.acked {
				ackFunc(func(*PacketAndToken) {}, c.persist, first, noopSLogger)()
			}

			var conn bytes.Buffer
			if err := newPublish(tc.dup).Write(&conn); err != nil {
				t.Fatal(err)
			}
			inboundFromStore := make(chan packets.ControlPacket)
			close(inboundFromStore)
			output := startIncomingComms(&conn, c, inboundFromStore, noopSLogger)

			delivered, pubrecs := 0, 0
		drainOutput:
			for {
				select {
				case msg, ok := <-output:
					if !ok {
						break drainOutput
					}
					if msg.err != nil && !errors.Is(msg.err, io.EOF) {
						t.Fatalf("unexpected error: %v", msg.err)
					}
					if msg.incomingPub != nil {
						delivered++
					}
					if msg.outbound != nil {
						if pr, ok := msg.outbound.p.(*packets.PubrecPacket); ok && pr.MessageID == messageID {
							pubrecs++
						}
					}
				case <-time.After(time.Second):
					t.Fatal("startIncomingComms did not complete")
				}
			}

			if tc.wantDeliver {
				if delivered != 1 || pubrecs != 0 {
					t.Errorf("expected publish to be delivered; got %d deliveries and %d PUBREC", delivered, pubrecs)
				}
			} else {
				if delivered != 0 || pubrecs != 1 {
					t.Errorf("expected PUBREC to be resent without delivery; got %d deliveries and %d PUBREC", delivered, pubrecs)
				}
				if !c.pubrecSent(messageID) {
					t.Error("stored PUBREC was replaced by the resent publish")
				}
			}
		})
	}
}

// Test_resumeKeepsInboundPubrec - Issue 791 - the stored PUBREC must survive a reconnection so that a PUBLISH resent
// by the broker after reconnecting is not delivered again.
func Test_resumeKeepsInboundPubrec(t *testing.T) {
	c := NewClient(NewClientOptions()).(*client)
	c.persist.Open()
	defer c.persist.Close()

	pr := packets.NewControlPacket(packets.Pubrec).(*packets.PubrecPacket)
	pr.MessageID = 9
	persistOutbound(c.persist, pr, noopSLogger)

	c.resume(false, nil)
	if !c.pubrecSent(9) {
		t.Error("resume discarded the stored PUBREC")
	}
}
