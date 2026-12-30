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
	persistedInbound      []packets.ControlPacket
	persistedOutbound     []packets.ControlPacket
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

func (c *testCommsFns) persistOutbound(p packets.ControlPacket) {
	c.persistedOutbound = append(c.persistedOutbound, p)
}

func (c *testCommsFns) persistInbound(p packets.ControlPacket) {
	c.persistedInbound = append(c.persistedInbound, p)
}

func (c *testCommsFns) pingRespReceived() {}

func Test_startIncomingComms_rejectsZeroMessageIDFromWire(t *testing.T) {
	cases := []struct {
		name string
		wire []byte
	}{
		{name: "suback", wire: []byte{0x90, 0x03, 0x00, 0x00, 0x00}},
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
			token := newToken(packets.Subscribe).(*SubscribeToken)
			token.subs = []string{"topic/a"}
			comms := &testCommsFns{token: token}
			inboundFromStore := make(chan packets.ControlPacket)
			close(inboundFromStore)

			output := startIncomingComms(bytes.NewReader(tc.wire), comms, inboundFromStore, noopSLogger)

			var received []incomingComms
		drain:
			for {
				select {
				case msg, ok := <-output:
					if !ok {
						break drain
					}
					received = append(received, msg)
				case <-time.After(time.Second):
					t.Fatal("startIncomingComms did not complete")
				}
			}

			gotInvalidErr := false
			for _, msg := range received {
				if errors.Is(msg.err, packets.ErrInvalidMessageID) {
					gotInvalidErr = true
				}
				if msg.outbound != nil {
					t.Errorf("unexpected outbound packet emitted: %T (MessageID=%d)", msg.outbound.p, msg.outbound.p.Details().MessageID)
				}
				if msg.incomingPub != nil {
					t.Errorf("unexpected incoming publish delivered: %+v", msg.incomingPub)
				}
			}
			if !gotInvalidErr {
				t.Fatalf("expected packets.ErrInvalidMessageID, got %+v", received)
			}
			select {
			case <-token.Done():
				t.Fatal("token must not be completed for MessageID 0")
			default:
			}
			if len(comms.freedIDs) != 0 {
				t.Errorf("unexpected freed IDs: %v", comms.freedIDs)
			}
			if len(comms.persistedInbound) != 0 {
				t.Errorf("unexpected persisted inbound packets: %v", comms.persistedInbound)
			}
			if len(comms.persistedOutbound) != 0 {
				t.Errorf("unexpected persisted outbound packets: %v", comms.persistedOutbound)
			}
		})
	}

	t.Run("publish_qos0_accepted", func(t *testing.T) {
		wire := []byte{0x30, 0x05, 0x00, 0x01, 'a', 'h', 'i'}
		comms := &testCommsFns{token: &DummyToken{}}
		inboundFromStore := make(chan packets.ControlPacket)
		close(inboundFromStore)

		output := startIncomingComms(bytes.NewReader(wire), comms, inboundFromStore, noopSLogger)
		var gotPub *packets.PublishPacket
		for msg := range output {
			if msg.incomingPub != nil {
				gotPub = msg.incomingPub
			} else if msg.err != nil && !errors.Is(msg.err, io.EOF) {
				t.Fatalf("unexpected error: %v", msg.err)
			}
		}
		if gotPub == nil || gotPub.Qos != 0 || gotPub.MessageID != 0 || gotPub.TopicName != "a" || string(gotPub.Payload) != "hi" {
			t.Fatalf("unexpected QoS 0 publish: %+v", gotPub)
		}
	})
}

func Test_startIncomingComms_rejectsZeroMessageIDFromStore(t *testing.T) {
	pubQoS1 := packets.NewControlPacket(packets.Publish).(*packets.PublishPacket)
	pubQoS1.Qos = 1
	pubQoS1.TopicName = "a"

	pubQoS2 := packets.NewControlPacket(packets.Publish).(*packets.PublishPacket)
	pubQoS2.Qos = 2
	pubQoS2.TopicName = "a"

	suback := packets.NewControlPacket(packets.Suback).(*packets.SubackPacket)
	suback.ReturnCodes = []byte{0}

	cases := []struct {
		name   string
		packet packets.ControlPacket
	}{
		{name: "suback", packet: suback},
		{name: "unsuback", packet: packets.NewControlPacket(packets.Unsuback)},
		{name: "publish_qos1", packet: pubQoS1},
		{name: "publish_qos2", packet: pubQoS2},
		{name: "puback", packet: packets.NewControlPacket(packets.Puback)},
		{name: "pubrec", packet: packets.NewControlPacket(packets.Pubrec)},
		{name: "pubrel", packet: packets.NewControlPacket(packets.Pubrel)},
		{name: "pubcomp", packet: packets.NewControlPacket(packets.Pubcomp)},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			token := newToken(packets.Subscribe).(*SubscribeToken)
			token.subs = []string{"a"}
			comms := &testCommsFns{token: token}
			inboundFromStore := make(chan packets.ControlPacket, 1)
			inboundFromStore <- tc.packet
			close(inboundFromStore)

			output := startIncomingComms(bytes.NewReader(nil), comms, inboundFromStore, noopSLogger)

			var received []incomingComms
		drain:
			for {
				select {
				case msg, ok := <-output:
					if !ok {
						break drain
					}
					received = append(received, msg)
				case <-time.After(time.Second):
					t.Fatal("startIncomingComms did not complete")
				}
			}

			gotInvalidErr := false
			for _, msg := range received {
				if errors.Is(msg.err, packets.ErrInvalidMessageID) {
					gotInvalidErr = true
				}
				if msg.outbound != nil {
					t.Errorf("unexpected outbound packet emitted: %T (MessageID=%d)", msg.outbound.p, msg.outbound.p.Details().MessageID)
				}
				if msg.incomingPub != nil {
					t.Errorf("unexpected incoming publish delivered: %+v", msg.incomingPub)
				}
			}
			if !gotInvalidErr {
				t.Fatalf("expected packets.ErrInvalidMessageID, got %+v", received)
			}
			select {
			case <-token.Done():
				t.Fatal("token must not be completed for MessageID 0")
			default:
			}
			if len(comms.freedIDs) != 0 {
				t.Errorf("unexpected freed IDs: %v", comms.freedIDs)
			}
			if len(comms.persistedOutbound) != 0 {
				t.Errorf("unexpected persisted outbound packets: %v", comms.persistedOutbound)
			}
		})
	}
}

func Test_ackFunc_ignoresZeroMessageID(t *testing.T) {
	for _, qos := range []byte{1, 2} {
		t.Run(packets.PacketNames[packets.Publish]+"_qos"+string('0'+qos), func(t *testing.T) {
			pub := packets.NewControlPacket(packets.Publish).(*packets.PublishPacket)
			pub.Qos = qos
			pub.TopicName = "a"
			pub.MessageID = 0

			sent := false
			store := &TestStore{}
			ack := ackFunc(func(*PacketAndToken) {
				sent = true
			}, store, pub, noopSLogger)
			ack()

			if sent {
				t.Errorf("ackFunc emitted an acknowledgement for QoS %d publish with MessageID 0", qos)
			}
			if len(store.mput) != 0 || len(store.mdel) != 0 {
				t.Errorf("ackFunc modified store for MessageID 0: put=%v del=%v", store.mput, store.mdel)
			}
		})
	}
}
