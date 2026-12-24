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
	"fmt"
	"io"
	"net"
	"net/url"
	"reflect"
	"sync"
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

func (c *testCommsFns) persistInboundPublish(*packets.PublishPacket) bool { return false }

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
				ackFunc(func(*PacketAndToken) {}, c.persist, &c.inboundMu, c.inboundSessionCheck(), first, noopSLogger)()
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

// Test_persistInboundPublish_waitsForAck - Issue 791 - the check for a stored PUBREC and the write of a resent
// PUBLISH must be atomic with the PUBREC write made by the application's ACK. Otherwise a retransmission checked
// before the PUBREC is stored overwrites it, and later retransmissions are delivered again.
func Test_persistInboundPublish_waitsForAck(t *testing.T) {
	c := NewClient(NewClientOptions()).(*client)
	c.persist.Open()
	defer c.persist.Close()

	first := packets.NewControlPacket(packets.Publish).(*packets.PublishPacket)
	first.Qos, first.MessageID, first.TopicName, first.Payload = 2, 9, "qos2/topic", []byte("payload")
	c.persistInbound(first)
	resent := packets.NewControlPacket(packets.Publish).(*packets.PublishPacket)
	resent.Qos, resent.Dup, resent.MessageID, resent.TopicName, resent.Payload = 2, true, 9, "qos2/topic", []byte("payload")

	// The ACK is storing PUBREC (it holds inboundMu) when the retransmission arrives
	c.inboundMu.Lock()
	result := make(chan bool)
	go func() { result <- c.persistInboundPublish(resent) }()
	select {
	case <-result:
		t.Fatal("persistInboundPublish did not wait for the PUBREC write in progress")
	case <-time.After(50 * time.Millisecond):
	}
	pr := packets.NewControlPacket(packets.Pubrec).(*packets.PubrecPacket)
	pr.MessageID = 9
	persistOutbound(c.persist, pr, noopSLogger)
	c.inboundMu.Unlock()

	if !<-result {
		t.Error("resent PUBLISH was treated as new after PUBREC was stored")
	}
	if !c.pubrecSent(9) {
		t.Error("stored PUBREC was overwritten by the resent PUBLISH")
	}
}

// Test_ackFunc_qos2StaleAck - Issue 791 - an ACK must only record PUBREC for the PUBLISH it acknowledges. A late ACK
// (from a duplicate delivered before the first ACK, or after the flow completed and the identifier was reused) must
// not mark another PUBLISH as acknowledged. PUBREC is not sent when the identifier has been reused by a newer PUBLISH
// (the broker would take it as the acknowledgement of that PUBLISH); it is still sent in every other case.
func Test_ackFunc_qos2StaleAck(t *testing.T) {
	newPublish := func(payload string) *packets.PublishPacket {
		p := packets.NewControlPacket(packets.Publish).(*packets.PublishPacket)
		p.Qos, p.MessageID, p.TopicName, p.Payload = 2, 9, "qos2/topic", []byte(payload)
		return p
	}
	acked := newPublish("first")

	tests := []struct {
		name       string
		stored     packets.ControlPacket // inbound store entry for the identifier when the ACK runs
		wantPubrec bool                  // PUBREC recorded in the store after the ACK
		wantStored packets.ControlPacket // otherwise the entry that must still be stored (nil = none)
		wantSent   int                   // number of PUBREC sent
	}{
		{name: "publish being acknowledged", stored: acked, wantPubrec: true, wantSent: 1},
		{name: "same publish decoded from a file store", stored: newPublish("first"), wantPubrec: true, wantSent: 1},
		{name: "identifier reused by a newer publish", stored: newPublish("second"), wantStored: newPublish("second"), wantSent: 0},
		{name: "flow already completed", stored: nil, wantSent: 1},
		{name: "already acknowledged", stored: &packets.PubrecPacket{FixedHeader: packets.FixedHeader{MessageType: packets.Pubrec}, MessageID: 9}, wantPubrec: true, wantSent: 1},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			c := NewClient(NewClientOptions()).(*client)
			c.persist.Open()
			defer c.persist.Close()
			if tc.stored != nil {
				c.persist.Put(inboundKeyFromMID(9), tc.stored)
			}

			sent := 0
			ackFunc(func(pt *PacketAndToken) {
				if _, ok := pt.p.(*packets.PubrecPacket); ok {
					sent++
				}
			}, c.persist, &c.inboundMu, c.inboundSessionCheck(), acked, noopSLogger)()

			if sent != tc.wantSent {
				t.Errorf("expected PUBREC to be sent %d times, sent %d", tc.wantSent, sent)
			}
			got := c.persist.Get(inboundKeyFromMID(9))
			if tc.wantPubrec {
				if !c.pubrecSent(9) {
					t.Errorf("expected PUBREC to be stored, got %T", got)
				}
				return
			}
			if tc.wantStored == nil {
				if got != nil {
					t.Errorf("expected nothing stored, got %T", got)
				}
				return
			}
			if p, ok := got.(*packets.PublishPacket); !ok || !samePublish(p, tc.wantStored.(*packets.PublishPacket)) {
				t.Errorf("stale ACK replaced the stored PUBLISH, got %T", got)
			}
		})
	}
}

// Test_discardInboundState - Issue 791 - before a new connection starts, stored inbound PUBLISH packets are removed.
// Stored PUBREC/PUBREL entries are kept only if the broker still has the session. Outbound entries are never removed.
func Test_discardInboundState(t *testing.T) {
	for _, tc := range []struct {
		name           string
		cleanSession   bool
		sessionPresent bool
		wantFlows      bool // inbound PUBREC/PUBREL kept
	}{
		{name: "session present", sessionPresent: true, wantFlows: true},
		{name: "no session", sessionPresent: false, wantFlows: false},
		{name: "clean session", cleanSession: true, sessionPresent: true, wantFlows: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := NewClient(NewClientOptions().SetClientID("test").SetCleanSession(tc.cleanSession)).(*client)
			c.persist.Open()
			defer c.persist.Close()

			pub := packets.NewControlPacket(packets.Publish).(*packets.PublishPacket)
			pub.Qos, pub.MessageID, pub.TopicName = 2, 1, "qos2/topic"
			c.persist.Put(inboundKeyFromMID(1), pub)
			pubrec := packets.NewControlPacket(packets.Pubrec).(*packets.PubrecPacket)
			pubrec.MessageID = 2
			c.persist.Put(inboundKeyFromMID(2), pubrec)
			pubrel := packets.NewControlPacket(packets.Pubrel).(*packets.PubrelPacket)
			pubrel.MessageID = 3
			c.persist.Put(inboundKeyFromMID(3), pubrel)
			outPub := packets.NewControlPacket(packets.Publish).(*packets.PublishPacket)
			outPub.Qos, outPub.MessageID, outPub.TopicName = 1, 1, "out/topic"
			c.persist.Put(outboundKeyFromMID(1), outPub)
			outPubrel := packets.NewControlPacket(packets.Pubrel).(*packets.PubrelPacket)
			outPubrel.MessageID = 2
			c.persist.Put(outboundKeyFromMID(2), outPubrel)

			c.discardInboundState(tc.sessionPresent)

			if c.persist.Get(inboundKeyFromMID(1)) != nil {
				t.Error("stored inbound PUBLISH was kept")
			}
			for _, id := range []uint16{2, 3} {
				if kept := c.persist.Get(inboundKeyFromMID(id)) != nil; kept != tc.wantFlows {
					t.Errorf("inbound entry %d: kept = %t, want %t", id, kept, tc.wantFlows)
				}
			}
			for _, id := range []uint16{1, 2} {
				if c.persist.Get(outboundKeyFromMID(id)) == nil {
					t.Errorf("outbound entry %d was removed", id)
				}
			}
		})
	}
}

// Test_resumeKeepsNewInboundPublish - Issue 791 - resume runs after the comms workers have started, so a PUBLISH
// received on the new connection can already be in the store. resume must not remove it, otherwise its ACK finds
// nothing, PUBREC is not recorded, and the broker's retransmission is delivered again.
func Test_resumeKeepsNewInboundPublish(t *testing.T) {
	c := NewClient(NewClientOptions()).(*client)
	c.persist.Open()
	defer c.persist.Close()

	pub := packets.NewControlPacket(packets.Publish).(*packets.PublishPacket)
	pub.Qos, pub.MessageID, pub.TopicName, pub.Payload = 2, 9, "qos2/topic", []byte("payload")
	c.persistInboundPublish(pub) // received on the new connection before resume reads the store

	c.resume(false, nil)
	ackFunc(func(*PacketAndToken) {}, c.persist, &c.inboundMu, c.inboundSessionCheck(), pub, noopSLogger)()

	if !c.pubrecSent(9) {
		t.Errorf("PUBREC not recorded after resume, store holds %T", c.persist.Get(inboundKeyFromMID(9)))
	}
}

// Test_reconnectWithoutSessionDeliversReusedID - Issue 791 - a PUBREC stored during an earlier session must not stop
// delivery of a PUBLISH that reuses its identifier after the broker has started a new session.
//
// Connection 1: the client receives QoS 2 PUBLISH 9 and sends PUBREC; the connection drops before PUBREL.
// Connection 2: the broker has no session (SessionPresent=false); it reuses identifier 9 for a new PUBLISH, but the
// connection drops before that PUBLISH reaches the client.
// Connection 3: the session is present and the broker resends the new PUBLISH 9 with DUP set. It must be delivered.
func Test_reconnectWithoutSessionDeliversReusedID(t *testing.T) {
	const timeout = 5 * time.Second
	received := make(chan string, 10)
	brokerErr := make(chan error, 3)
	done := make(chan struct{})
	defer close(done)

	newPublish := func(payload string, dup bool) *packets.PublishPacket {
		p := packets.NewControlPacket(packets.Publish).(*packets.PublishPacket)
		p.Qos, p.Dup, p.MessageID, p.TopicName, p.Payload = 2, dup, 9, "qos2/topic", []byte(payload)
		return p
	}
	// broker runs one connection: CONNACK, then optionally a PUBLISH, waiting for its PUBREC.
	broker := func(conn net.Conn, sessionPresent bool, pub *packets.PublishPacket, keepOpen bool) error {
		defer conn.Close()
		if err := conn.SetReadDeadline(time.Now().Add(timeout)); err != nil {
			return err
		}
		if p, err := packets.ReadPacket(conn); err != nil {
			return err
		} else if _, ok := p.(*packets.ConnectPacket); !ok {
			return fmt.Errorf("expected CONNECT, got %v", p)
		}
		connack := packets.NewControlPacket(packets.Connack).(*packets.ConnackPacket)
		connack.SessionPresent = sessionPresent
		if err := connack.Write(conn); err != nil {
			return err
		}
		if pub == nil {
			return nil
		}
		if err := pub.Write(conn); err != nil {
			return err
		}
		for {
			p, err := packets.ReadPacket(conn)
			if err != nil {
				return err
			}
			if pr, ok := p.(*packets.PubrecPacket); ok && pr.MessageID == 9 {
				break
			}
		}
		if keepOpen {
			<-done
		}
		return nil
	}

	var attempt int
	var mu sync.Mutex
	opts := NewClientOptions().AddBroker("tcp://unused:1883").SetClientID("test").SetCleanSession(false).
		SetAutoReconnect(true).SetKeepAlive(0).SetConnectTimeout(timeout).
		SetDefaultPublishHandler(func(_ Client, m Message) { received <- string(m.Payload()) })
	opts.SetCustomOpenConnectionFn(func(_ *url.URL, _ ClientOptions) (net.Conn, error) {
		mu.Lock()
		n := attempt
		attempt++
		mu.Unlock()
		clientConn, brokerConn := net.Pipe()
		go func() {
			switch n {
			case 0:
				brokerErr <- broker(brokerConn, false, newPublish("old", false), false)
			case 1:
				brokerErr <- broker(brokerConn, false, nil, false)
			case 2:
				brokerErr <- broker(brokerConn, true, newPublish("new", true), true)
			default:
				brokerConn.Close()
			}
		}()
		return clientConn, nil
	})
	c := NewClient(opts).(*client)
	defer c.Disconnect(0)
	if token := c.Connect(); !token.WaitTimeout(timeout) || token.Error() != nil {
		t.Fatalf("connect failed: %v", token.Error())
	}

	for _, want := range []string{"old", "new"} {
		select {
		case got := <-received:
			if got != want {
				t.Fatalf("expected %q to be delivered, got %q", want, got)
			}
		case <-time.After(timeout):
			t.Fatalf("%q was not delivered", want)
		}
	}
	for i := 0; i < 2; i++ { // connections 1 and 2 have completed
		if err := <-brokerErr; err != nil {
			t.Fatalf("broker: %v", err)
		}
	}
}

// Test_delayedAckFromOldSession - Issue 791 - an ACK for a message received in an earlier session must not mark an
// identical PUBLISH, that uses the same identifier in a new session, as acknowledged.
//
// Connection 1: the client receives QoS 2 PUBLISH 9; the application does not acknowledge it before the connection drops.
// Connection 2: the broker has no session (SessionPresent=false) and sends a new PUBLISH 9 with the same topic and
// payload. The application acknowledges the first message, then the connection drops.
// Connection 3: the session is present and the broker resends the new PUBLISH 9 with DUP set. It must be delivered.
func Test_delayedAckFromOldSession(t *testing.T) {
	const timeout = 5 * time.Second
	received := make(chan Message, 10)
	brokerErr := make(chan error, 3)
	drop := make(chan struct{}) // a value closes the current connection from the broker side

	broker := func(conn net.Conn, sessionPresent, dup bool) error {
		defer conn.Close()
		if err := conn.SetReadDeadline(time.Now().Add(timeout)); err != nil {
			return err
		}
		if _, err := packets.ReadPacket(conn); err != nil { // CONNECT
			return err
		}
		connack := packets.NewControlPacket(packets.Connack).(*packets.ConnackPacket)
		connack.SessionPresent = sessionPresent
		if err := connack.Write(conn); err != nil {
			return err
		}
		pub := packets.NewControlPacket(packets.Publish).(*packets.PublishPacket)
		pub.Qos, pub.Dup, pub.MessageID, pub.TopicName, pub.Payload = 2, dup, 9, "qos2/topic", []byte("same")
		if err := pub.Write(conn); err != nil {
			return err
		}
		go func() { _, _ = io.Copy(io.Discard, conn) }() // net.Pipe is unbuffered, so accept anything the client writes
		<-drop
		return nil
	}

	var attempt int
	var mu sync.Mutex
	opts := NewClientOptions().AddBroker("tcp://unused:1883").SetClientID("test").SetCleanSession(false).
		SetAutoReconnect(true).SetKeepAlive(0).SetConnectTimeout(timeout).SetAutoAckDisabled(true).
		SetDefaultPublishHandler(func(_ Client, m Message) { received <- m })
	opts.SetCustomOpenConnectionFn(func(_ *url.URL, _ ClientOptions) (net.Conn, error) {
		mu.Lock()
		n := attempt
		attempt++
		mu.Unlock()
		clientConn, brokerConn := net.Pipe()
		if n > 2 {
			brokerConn.Close()
			return clientConn, nil
		}
		go func() { brokerErr <- broker(brokerConn, n == 2, n == 2) }()
		return clientConn, nil
	})
	c := NewClient(opts).(*client)
	defer c.Disconnect(0)
	if token := c.Connect(); !token.WaitTimeout(timeout) || token.Error() != nil {
		t.Fatalf("connect failed: %v", token.Error())
	}

	next := func(what string) Message {
		t.Helper()
		select {
		case m := <-received:
			return m
		case <-time.After(timeout):
			t.Fatalf("%s was not delivered", what)
			return nil
		}
	}
	endConnection := func() {
		t.Helper()
		drop <- struct{}{}
		if err := <-brokerErr; err != nil {
			t.Fatalf("broker: %v", err)
		}
	}

	old := next("message of the first session")
	endConnection()
	next("message of the second session") // never acknowledged
	old.Ack()
	if c.pubrecSent(9) {
		t.Error("the ACK of the old message was recorded for the new one")
	}
	endConnection()
	next("resent message of the second session")
	endConnection()
}

// Test_connectCleanSessionKeepsNewInbound - Issue 791 - with CleanSession set, Connect clears the store before anything
// can be received, so the state of a message that arrives straight after CONNACK is not erased.
func Test_connectCleanSessionKeepsNewInbound(t *testing.T) {
	store := &resetOrderStore{MemoryStore: NewMemoryStore()}
	const timeout = 5 * time.Second
	received := make(chan struct{}, 1)
	opts := NewClientOptions().AddBroker("tcp://unused:1883").SetClientID("test").SetCleanSession(true).
		SetAutoReconnect(false).SetKeepAlive(0).SetConnectTimeout(timeout).SetStore(store).SetAutoAckDisabled(true).
		SetDefaultPublishHandler(func(Client, Message) { received <- struct{}{} })
	opts.SetCustomOpenConnectionFn(func(_ *url.URL, _ ClientOptions) (net.Conn, error) {
		clientConn, brokerConn := net.Pipe()
		go func() {
			defer brokerConn.Close()
			if _, err := packets.ReadPacket(brokerConn); err != nil {
				return
			}
			if err := packets.NewControlPacket(packets.Connack).Write(brokerConn); err != nil {
				return
			}
			pub := packets.NewControlPacket(packets.Publish).(*packets.PublishPacket)
			pub.Qos, pub.MessageID, pub.TopicName = 2, 9, "qos2/topic"
			if err := pub.Write(brokerConn); err != nil {
				return
			}
			_, _ = io.Copy(io.Discard, brokerConn) // until the client disconnects
		}()
		return clientConn, nil
	})
	// OnConnect is called from startCommsWorkers, so the store must have been reset by then.
	resetFirst := make(chan bool, 1)
	opts.SetOnConnectHandler(func(Client) { resetFirst <- store.wasReset() })
	store.onReset = func() { time.Sleep(50 * time.Millisecond) } // widen the window for a late reset
	c := NewClient(opts).(*client)
	defer c.Disconnect(0)
	if token := c.Connect(); !token.WaitTimeout(timeout) || token.Error() != nil {
		t.Fatalf("connect failed: %v", token.Error())
	}
	select {
	case <-received:
	case <-time.After(timeout):
		t.Fatal("message was not delivered")
	}
	if !<-resetFirst {
		t.Error("the store was reset after the comms workers started")
	}
	if _, ok := c.persist.Get(inboundKeyFromMID(9)).(*packets.PublishPacket); !ok {
		t.Errorf("stored PUBLISH was erased, store holds %T", c.persist.Get(inboundKeyFromMID(9)))
	}
}

// resetOrderStore is a MemoryStore that records whether Reset has completed.
type resetOrderStore struct {
	*MemoryStore
	mu      sync.Mutex
	reset   bool
	onReset func()
}

func (s *resetOrderStore) Reset() {
	s.onReset()
	s.MemoryStore.Reset()
	s.mu.Lock()
	defer s.mu.Unlock()
	s.reset = true
}

func (s *resetOrderStore) wasReset() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.reset
}
