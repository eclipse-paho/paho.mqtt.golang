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
 *   http://www.eclipse.org/org/documents/edl-v10.php/
 *
 * Contributors:
 *    Allan Stockdill-Mander
 */

package packets

import (
	"bytes"
	"testing"
)

// TestConnackReservedReturnCode verifies that CONNACK packets carrying a
// reserved return code (0x06 through 0xff per MQTT 3.1.1 section 3.2.2.3)
// are rejected as a protocol error, while defined return codes (0x00-0x05)
// continue to decode successfully.
func TestConnackReservedReturnCode(t *testing.T) {
	for rc := 0x00; rc <= 0x05; rc++ {
		ca := &ConnackPacket{
			FixedHeader:  FixedHeader{MessageType: Connack},
			ReturnCode:   byte(rc),
		}
		var buf bytes.Buffer
		if err := ca.Write(&buf); err != nil {
			t.Fatalf("rc 0x%02x: Write failed: %v", rc, err)
		}
		if _, err := ReadPacket(&buf); err != nil {
			t.Errorf("rc 0x%02x: expected success, got error: %v", rc, err)
		}
	}

	for rc := 0x06; rc <= 0xff; rc++ {
		ca := &ConnackPacket{
			FixedHeader: FixedHeader{MessageType: Connack},
			ReturnCode:  byte(rc),
		}
		var buf bytes.Buffer
		if err := ca.Write(&buf); err != nil {
			t.Fatalf("rc 0x%02x: Write failed: %v", rc, err)
		}
		if _, err := ReadPacket(&buf); err == nil {
			t.Errorf("rc 0x%02x: expected reserved-code error, got nil", rc)
		}
	}
}