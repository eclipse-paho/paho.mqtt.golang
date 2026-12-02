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
	"fmt"
	"io/ioutil"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/eclipse/paho.mqtt.golang/packets"
)

// storedPath returns the canonical file that holds key.
func storedPath(t *testing.T, f *FileStore, key string) string {
	t.Helper()
	return filepath.Join(f.directory, key+msgExt)
}

/**********************************************
 **** A mock store implementation for test ****
 **********************************************/

type TestStore struct {
	mput []uint16
	mget []uint16
	mdel []uint16
}

func (ts *TestStore) Open() {
}

func (ts *TestStore) Close() {
}

func (ts *TestStore) Put(key string, m packets.ControlPacket) {
	ts.mput = append(ts.mput, m.Details().MessageID)
}

func (ts *TestStore) Get(key string) packets.ControlPacket {
	mid := mIDFromKey(key)
	ts.mget = append(ts.mget, mid)
	return nil
}

func (ts *TestStore) All() []string {
	return nil
}

func (ts *TestStore) Del(key string) {
	mid := mIDFromKey(key)
	ts.mdel = append(ts.mdel, mid)
}

func (ts *TestStore) Reset() {
}

/*******************
 **** FileStore ****
 *******************/

func Test_NewFileStore(t *testing.T) {
	storedir := "/tmp/TestStore/_new"
	f := NewFileStore(storedir)
	if f.opened {
		t.Fatalf("filestore was opened without opening it")
	}
	if f.directory != storedir {
		t.Fatalf("filestore directory is wrong")
	}
	// storedir might exist or might not, just like with a real client
	// the point is, we don't care, we just want it to exist after it is
	// opened
}

func Test_FileStore_Open(t *testing.T) {
	storedir := "/tmp/TestStore/_open"

	f := NewFileStore(storedir)
	f.Open()
	if !f.opened {
		t.Fatalf("filestore was not set open")
	}
	if f.directory != storedir {
		t.Fatalf("filestore directory is wrong")
	}
	if !exists(storedir) {
		t.Fatalf("filestore directory does not exst after opening it")
	}
}

func Test_FileStore_Close(t *testing.T) {
	storedir := "/tmp/TestStore/_unopen"
	f := NewFileStore(storedir)
	f.Open()
	if !f.opened {
		t.Fatalf("filestore was not set open")
	}
	if f.directory != storedir {
		t.Fatalf("filestore directory is wrong")
	}
	if !exists(storedir) {
		t.Fatalf("filestore directory does not exst after opening it")
	}

	f.Close()
	if f.opened {
		t.Fatalf("filestore was still open after unopen")
	}
	if !exists(storedir) {
		t.Fatalf("filestore was deleted after unopen")
	}
}

func Test_FileStore_write(t *testing.T) {
	storedir := t.TempDir()
	f := NewFileStore(storedir)
	f.Open()
	defer f.Close()

	pm := packets.NewControlPacket(packets.Publish).(*packets.PublishPacket)
	pm.Qos = 1
	pm.TopicName = "a/b/c"
	pm.Payload = []byte{0xBE, 0xEF, 0xED}
	pm.MessageID = 91

	key := inboundKeyFromMID(pm.MessageID)
	f.Put(key, pm)

	msgPath := storedPath(t, f, key)
	name := filepath.Base(msgPath)
	if name != key+msgExt {
		t.Fatalf("message file %q does not use the canonical name %q", name, key+msgExt)
	}
	f.RLock()
	sequence := f.sequences[key]
	f.RUnlock()
	if sequence == 0 {
		t.Fatalf("message %q has no recorded sequence", key)
	}
	if !exists(filepath.Join(storedir, sequenceIndexName)) {
		t.Fatalf("sequence index was not written")
	}
	if f.Get(key) == nil {
		t.Fatalf("message not in store")
	}
}

func Test_FileStore_Get(t *testing.T) {
	storedir := t.TempDir()
	f := NewFileStore(storedir)
	f.Open()
	defer f.Close()
	pm := packets.NewControlPacket(packets.Publish).(*packets.PublishPacket)
	pm.Qos = 1
	pm.TopicName = "/a/b/c"
	pm.Payload = []byte{0xBE, 0xEF, 0xED}
	pm.MessageID = 120

	key := outboundKeyFromMID(pm.MessageID)
	f.Put(key, pm)

	if !exists(storedPath(t, f, key)) {
		t.Fatalf("message not in store")
	}

	exp := []byte{
		/* msg type */
		0x32, // qos 1

		/* remlen */
		0x0d,

		/* topic, msg id in varheader */
		0x00, // length of topic
		0x06,
		0x2F, // /
		0x61, // a
		0x2F, // /
		0x62, // b
		0x2F, // /
		0x63, // c

		/* msg id (is always 2 bytes) */
		0x00,
		0x78,

		/*payload */
		0xBE,
		0xEF,
		0xED,
	}

	m := f.Get(key)

	if m == nil {
		t.Fatalf("message not retreived from store")
	}

	var msg bytes.Buffer
	if err := m.Write(&msg); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(exp, msg.Bytes()) {
		t.Fatal("message from store not same as what went in", msg.Bytes())
	}
}

func Test_FileStore_Get_Corrupted(t *testing.T) {
	storedir := t.TempDir()
	f := NewFileStore(storedir)
	f.Open()
	defer f.Close()
	pm := packets.NewControlPacket(packets.Publish).(*packets.PublishPacket)
	pm.Qos = 1
	pm.TopicName = "/a/b/c"
	pm.Payload = []byte{0xBE, 0xEF, 0xED}
	pm.MessageID = 120

	key := outboundKeyFromMID(pm.MessageID)

	exp := []byte{
		/* msg type */
		0x32, // qos 1

		/* remlen */
		0x0d,

		/* topic, msg id in varheader */
		0x00, // length of topic
		0x06,
		// Oh no the rest is gone!
	}

	file, err := os.Create(storedir + "/o.120.msg")
	chkerr(err)
	_, err = file.Write(exp)
	chkerr(err)
	chkerr(file.Close())

	if !exists(storedir + "/o.120.msg") {
		t.Fatalf("corrupt message not in store")
	}

	m := f.Get(key)

	if m != nil {
		t.Fatalf("corrupted message retrieved from store")
	}

	if exists(storedir + "/o.120.msg") {
		t.Fatalf("corrupt message left in store")
	}

	if !exists(storedir + "/o.120.msg.CORRUPT") {
		t.Fatalf("corrupt message not archived")
	}

	contents, err := ioutil.ReadFile(storedir + "/o.120.msg.CORRUPT")
	chkerr(err)

	if !bytes.Equal(exp, contents) {
		t.Fatal("archived corrupted bytes not the same as those saved", exp, contents)
	}
}

// Test_FileStore_Open_FailsFastWhenDirectoryUnusable verifies that Open() fails fast (panics)
// when the store directory cannot be used, rather than allowing the problem to surface later as
// a panic mid-operation or as silent message loss. See issue #720.
//
// The store is pointed at a path that is a regular file rather than a directory; Open() cannot
// create its temporary write-test file underneath it. Using a regular file (instead of relying on
// filesystem permissions) keeps the test independent of the user it runs as (root bypasses perms).
func Test_FileStore_Open_FailsFastWhenDirectoryUnusable(t *testing.T) {
	notADir := t.TempDir() + "/iamafile"
	if err := os.WriteFile(notADir, []byte("x"), 0600); err != nil {
		t.Fatalf("failed to set up test file: %v", err)
	}

	defer func() {
		if r := recover(); r == nil {
			t.Fatal("expected Open() to panic when the store directory is unusable, but it did not")
		}
	}()

	f := NewFileStore(notADir)
	f.Open()
}

// Test_FileStore_Get_UnreadableFileArchived verifies that, once the store is open, a file that
// exists but cannot be opened (e.g. written by a different user) is archived and skipped rather
// than causing a panic that would bring down a long-running client. See issue #720.
func Test_FileStore_Get_UnreadableFileArchived(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("file permission semantics differ on Windows")
	}
	if os.Geteuid() == 0 {
		t.Skip("test relies on file permissions, which root bypasses")
	}

	storedir := t.TempDir()
	f := NewFileStore(storedir)
	f.Open()

	pm := packets.NewControlPacket(packets.Publish).(*packets.PublishPacket)
	pm.Qos = 1
	pm.TopicName = "a/b/c"
	pm.Payload = []byte{0xBE, 0xEF, 0xED}
	pm.MessageID = 42
	key := outboundKeyFromMID(pm.MessageID)
	f.Put(key, pm)

	msgPath := storedPath(t, f, key)
	if !exists(msgPath) {
		t.Fatalf("message was not stored")
	}
	// Make the file impossible to open while leaving it present in the directory.
	if err := os.Chmod(msgPath, 0000); err != nil {
		t.Fatalf("failed to chmod test file: %v", err)
	}

	// Get must not panic; it should archive the unreadable file and return nil.
	var m packets.ControlPacket
	func() {
		defer func() {
			if r := recover(); r != nil {
				t.Fatalf("Get() panicked on an unreadable file: %v", r)
			}
		}()
		m = f.Get(key)
	}()

	if m != nil {
		t.Fatal("expected nil for an unreadable message")
	}
	if exists(msgPath) {
		t.Fatal("unreadable message should have been moved out of the store")
	}
	if !exists(msgPath + corruptExt) {
		t.Fatal("unreadable message should have been archived as .CORRUPT")
	}
}

func Test_FileStore_All(t *testing.T) {
	storedir := t.TempDir()
	f := NewFileStore(storedir)
	f.Open()
	defer f.Close()
	pm := packets.NewControlPacket(packets.Publish).(*packets.PublishPacket)
	pm.Qos = 2
	pm.TopicName = "/t/r/v"
	pm.Payload = []byte{0x01, 0x02}
	pm.MessageID = 121

	key := outboundKeyFromMID(pm.MessageID)
	f.Put(key, pm)

	keys := f.All()
	if len(keys) != 1 {
		t.Logf("Keys: %s", keys)
		t.Fatalf("FileStore.All does not have the messages")
	}

	if keys[0] != "o.121" {
		t.Fatalf("FileStore.All has wrong key")
	}
}

// Test_FileStore_All_ExternalFile verifies a canonical message file created after Open is listed
// and retrievable without reopening the store.
func Test_FileStore_All_ExternalFile(t *testing.T) {
	storedir := t.TempDir()
	f := NewFileStore(storedir)
	f.Open()
	defer f.Close()

	key := outboundKeyFromMID(33)
	file, err := os.Create(filepath.Join(storedir, key+msgExt))
	if err != nil {
		t.Fatalf("create external message: %v", err)
	}
	if err := testPacket(33, "external").Write(file); err != nil {
		t.Fatalf("write external message: %v", err)
	}
	if err := file.Close(); err != nil {
		t.Fatalf("close external message: %v", err)
	}

	if keys := f.All(); len(keys) != 1 || keys[0] != key {
		t.Fatalf("external message not listed: got %v, want [%s]", keys, key)
	}
	if f.Get(key) == nil {
		t.Fatalf("external message not retrieved")
	}
}

// Test_FileStore_ArchiveFailureKeepsMessageDeletable verifies that a failed archival move does not
// drop the store's knowledge of the file: the message is still listed and Del can remove it.
func Test_FileStore_ArchiveFailureKeepsMessageDeletable(t *testing.T) {
	storedir := t.TempDir()
	f := NewFileStore(storedir)
	f.Open()
	defer f.Close()

	key := outboundKeyFromMID(44)
	f.Put(key, testPacket(44, "broken"))
	msgPath := storedPath(t, f, key)

	// Make the message unreadable and block the archival rename with a directory at its target.
	if err := os.WriteFile(msgPath, []byte{0x32}, 0600); err != nil {
		t.Fatalf("corrupt message: %v", err)
	}
	if err := os.Mkdir(msgPath+corruptExt, 0700); err != nil {
		t.Fatalf("create archival blocker: %v", err)
	}

	if m := f.Get(key); m != nil {
		t.Fatalf("corrupted message retrieved from store")
	}
	if !exists(msgPath) {
		t.Fatalf("message file was removed although archival failed")
	}
	f.RLock()
	_, tracked := f.sequences[key]
	f.RUnlock()
	if !tracked {
		t.Fatalf("sequence entry was dropped although archival failed")
	}
	if keys := f.All(); len(keys) != 1 || keys[0] != key {
		t.Fatalf("message not listed after a failed archival: got %v, want [%s]", keys, key)
	}

	f.Del(key)
	if exists(msgPath) {
		t.Fatalf("message file still exists after deletion")
	}
}

func testPacket(mid uint16, topic string) packets.ControlPacket {
	pm := packets.NewControlPacket(packets.Publish).(*packets.PublishPacket)
	pm.Qos = 1
	pm.TopicName = topic
	pm.Payload = []byte(fmt.Sprintf("Message %d", mid))
	pm.MessageID = mid
	return pm
}

// Test_FileStore_All_RapidWriteRead covers https://github.com/eclipse-paho/paho.mqtt.golang/issues/799.
// all() used to order the stored keys by file ModTime alone. A filesystem whose timestamp resolution
// is coarse (Linux may serve a "coarse" current time and FAT only keeps whole seconds) stamps files
// written in quick succession identically, leaving the order in which queued QoS 1/2 messages are
// resent after a reconnect up to directory-read order rather than the order they were published in.
// The recorded sequence now defines that order, independent of any timestamp.
func Test_FileStore_All_RapidWriteRead(t *testing.T) {
	const messageCount = 100
	const topic = "rapid/write/read"

	storedir := t.TempDir()
	f := NewFileStore(storedir)
	f.Open()

	expectedKeys := make([]string, 0, messageCount)
	for i := 1; i <= messageCount; i++ {
		mid := uint16(i)
		key := outboundKeyFromMID(mid)
		f.Put(key, testPacket(mid, topic))
		expectedKeys = append(expectedKeys, key)
	}
	f.Close()

	// Pin every file to the same timestamp: the worst case a coarse filesystem can produce.
	pinned := time.Unix(1_700_000_000, 0)
	entries, err := os.ReadDir(storedir)
	if err != nil {
		t.Fatalf("read store directory: %v", err)
	}
	for _, entry := range entries {
		if err := os.Chtimes(filepath.Join(storedir, entry.Name()), pinned, pinned); err != nil {
			t.Fatalf("pin timestamp of %s: %v", entry.Name(), err)
		}
	}

	// Reopen the store so that every assertion below is backed by the files on disk.
	f = NewFileStore(storedir)
	f.Open()
	defer f.Close()

	keys := f.All()
	if len(keys) != messageCount {
		t.Fatalf("expected %d stored messages, got %d", messageCount, len(keys))
	}
	for i, key := range keys {
		if key != expectedKeys[i] {
			t.Fatalf("stored messages out of order at index %d: got key %q, want %q", i, key, expectedKeys[i])
		}
		if m := f.Get(key); m == nil {
			t.Fatalf("message %q was not retrieved from the store", key)
		}
	}
}

// Test_FileStore_Put_SequenceIndex checks the persisted name stays canonical (so older releases
// can still read the store) while the write order is recorded in the index, and that rewriting a
// key replaces its file instead of leaving two files behind.
func Test_FileStore_Put_SequenceIndex(t *testing.T) {
	storedir := t.TempDir()
	f := NewFileStore(storedir)
	f.Open()
	defer f.Close()

	key := outboundKeyFromMID(7)
	f.Put(key, testPacket(7, "sequence/write"))

	name := filepath.Base(storedPath(t, f, key))
	if name != key+msgExt {
		t.Fatalf("stored file %q does not use the canonical name %q", name, key+msgExt)
	}

	otherKey := outboundKeyFromMID(8)
	f.Put(otherKey, testPacket(8, "sequence/write"))
	f.RLock()
	first, second := f.sequences[key], f.sequences[otherKey]
	f.RUnlock()
	if first == 0 || second == 0 {
		t.Fatalf("writes were not recorded in the sequence index: %d, %d", first, second)
	}
	if second <= first {
		t.Fatalf("second write got sequence %d, which does not follow the first write's %d", second, first)
	}

	f.Put(key, testPacket(7, "sequence/write"))
	if entries, err := os.ReadDir(storedir); err != nil {
		t.Fatalf("read store directory: %v", err)
	} else {
		messageFiles := 0
		for _, entry := range entries {
			if strings.HasSuffix(entry.Name(), msgExt) {
				messageFiles++
			}
		}
		if messageFiles != 2 {
			t.Fatalf("expected 2 message files after replacing a key, got %d", messageFiles)
		}
	}
	if keys := f.All(); len(keys) != 2 {
		t.Fatalf("expected 2 stored messages after replacing a key, got %v", keys)
	}
	f.RLock()
	replaced := f.sequences[key]
	f.RUnlock()
	if replaced <= second {
		t.Fatalf("rewriting a key got sequence %d, which does not follow %d", replaced, second)
	}
}

// Test_FileStore_ResumeContinuesSequence verifies a reopened store keeps writing after the highest
// sequence already on disk, so messages written after a restart are resent after the older ones.
func Test_FileStore_ResumeContinuesSequence(t *testing.T) {
	storedir := t.TempDir()
	f := NewFileStore(storedir)
	f.Open()
	for mid := uint16(1); mid <= 3; mid++ {
		f.Put(outboundKeyFromMID(mid), testPacket(mid, "resume"))
	}
	f.Close()

	f = NewFileStore(storedir)
	f.Open()
	defer f.Close()
	f.Put(outboundKeyFromMID(4), testPacket(4, "resume"))

	want := "o.1,o.2,o.3,o.4"
	if got := strings.Join(f.All(), ","); got != want {
		t.Fatalf("reopened store returned %q, want %q", got, want)
	}
}

// Test_FileStore_LegacyFilesStillReadable covers stores written by older releases, whose files are
// named "<key>.msg" with no sequence. They must still be listed and read, and a Put of the same key
// must record its sequence without changing the canonical file name.
func Test_FileStore_LegacyFilesStillReadable(t *testing.T) {
	storedir := t.TempDir()
	key := inboundKeyFromMID(5)
	legacyPath := filepath.Join(storedir, key+msgExt)
	legacy, err := os.Create(legacyPath)
	if err != nil {
		t.Fatalf("create legacy message: %v", err)
	}
	if err := testPacket(5, "legacy").Write(legacy); err != nil {
		t.Fatalf("write legacy message: %v", err)
	}
	if err := legacy.Close(); err != nil {
		t.Fatalf("close legacy message: %v", err)
	}

	f := NewFileStore(storedir)
	f.Open()
	defer f.Close()

	if keys := f.All(); len(keys) != 1 || keys[0] != key {
		t.Fatalf("legacy message not listed: got %v, want [%s]", keys, key)
	}
	if f.Get(key) == nil {
		t.Fatalf("legacy message not retrieved")
	}

	f.Put(key, testPacket(5, "legacy"))
	if !exists(legacyPath) {
		t.Fatalf("canonical message file was removed")
	}
	f.RLock()
	sequence := f.sequences[key]
	f.RUnlock()
	if sequence == 0 {
		t.Fatalf("rewritten legacy message has no recorded sequence")
	}
	if keys := f.All(); len(keys) != 1 || keys[0] != key {
		t.Fatalf("replaced message not listed once: got %v, want [%s]", keys, key)
	}
}

func Test_FileStore_Del(t *testing.T) {
	storedir := t.TempDir()
	f := NewFileStore(storedir)
	f.Open()
	defer f.Close()

	pm := packets.NewControlPacket(packets.Publish).(*packets.PublishPacket)
	pm.Qos = 1
	pm.TopicName = "a/b/c"
	pm.Payload = []byte{0xBE, 0xEF, 0xED}
	pm.MessageID = 17

	key := inboundKeyFromMID(pm.MessageID)
	f.Put(key, pm)

	msgPath := storedPath(t, f, key)
	if !exists(msgPath) {
		t.Fatalf("message not in store")
	}

	f.Del(key)

	if exists(msgPath) {
		t.Fatalf("message still exists after deletion")
	}
	if f.Get(key) != nil {
		t.Fatalf("deleted message was retrieved from store")
	}
}

func Test_FileStore_Reset(t *testing.T) {
	storedir := t.TempDir()
	f := NewFileStore(storedir)
	f.Open()
	defer f.Close()

	pm1 := packets.NewControlPacket(packets.Publish).(*packets.PublishPacket)
	pm1.Qos = 1
	pm1.TopicName = "/q/w/e"
	pm1.Payload = []byte{0xBB}
	pm1.MessageID = 71
	key1 := inboundKeyFromMID(pm1.MessageID)
	f.Put(key1, pm1)

	pm2 := packets.NewControlPacket(packets.Publish).(*packets.PublishPacket)
	pm2.Qos = 1
	pm2.TopicName = "/q/w/e"
	pm2.Payload = []byte{0xBB}
	pm2.MessageID = 72
	key2 := inboundKeyFromMID(pm2.MessageID)
	f.Put(key2, pm2)

	pm3 := packets.NewControlPacket(packets.Publish).(*packets.PublishPacket)
	pm3.Qos = 1
	pm3.TopicName = "/q/w/e"
	pm3.Payload = []byte{0xBB}
	pm3.MessageID = 73
	key3 := inboundKeyFromMID(pm3.MessageID)
	f.Put(key3, pm3)

	pm4 := packets.NewControlPacket(packets.Publish).(*packets.PublishPacket)
	pm4.Qos = 1
	pm4.TopicName = "/q/w/e"
	pm4.Payload = []byte{0xBB}
	pm4.MessageID = 74
	key4 := inboundKeyFromMID(pm4.MessageID)
	f.Put(key4, pm4)

	pm5 := packets.NewControlPacket(packets.Publish).(*packets.PublishPacket)
	pm5.Qos = 1
	pm5.TopicName = "/q/w/e"
	pm5.Payload = []byte{0xBB}
	pm5.MessageID = 75
	key5 := inboundKeyFromMID(pm5.MessageID)
	f.Put(key5, pm5)

	paths := []string{
		storedPath(t, f, key1),
		storedPath(t, f, key2),
		storedPath(t, f, key3),
		storedPath(t, f, key4),
		storedPath(t, f, key5),
	}
	if keys := f.All(); len(keys) != len(paths) {
		t.Fatalf("expected %d stored messages before reset, got %v", len(paths), keys)
	}

	f.Reset()

	for _, msgPath := range paths {
		if exists(msgPath) {
			t.Fatalf("message file %q still exists after reset", filepath.Base(msgPath))
		}
	}
	if keys := f.All(); len(keys) != 0 {
		t.Fatalf("messages still listed after reset: %v", keys)
	}
}

/*******************
 *** MemoryStore ***
 *******************/

func Test_NewMemoryStore(t *testing.T) {
	m := NewMemoryStore()
	if m == nil {
		t.Fatalf("MemoryStore could not be created")
	}
}

func Test_MemoryStore_Open(t *testing.T) {
	m := NewMemoryStore()
	m.Open()
	if !m.opened {
		t.Fatalf("MemoryStore was not set open")
	}
}

func Test_MemoryStore_Close(t *testing.T) {
	m := NewMemoryStore()
	m.Open()
	if !m.opened {
		t.Fatalf("MemoryStore was not set open")
	}

	m.Close()
	if m.opened {
		t.Fatalf("MemoryStore was still open after unopen")
	}
}

func Test_MemoryStore_Reset(t *testing.T) {
	m := NewMemoryStore()
	m.Open()

	pm := packets.NewControlPacket(packets.Publish).(*packets.PublishPacket)
	pm.Qos = 2
	pm.TopicName = "/f/r/s"
	pm.Payload = []byte{0xAB}
	pm.MessageID = 81

	key := outboundKeyFromMID(pm.MessageID)
	m.Put(key, pm)

	if len(m.messages) != 1 {
		t.Fatalf("message not in memstore")
	}

	m.Reset()

	if len(m.messages) != 0 {
		t.Fatalf("reset did not clear memstore")
	}
}

func Test_MemoryStore_write(t *testing.T) {
	m := NewMemoryStore()
	m.Open()

	pm := packets.NewControlPacket(packets.Publish).(*packets.PublishPacket)
	pm.Qos = 1
	pm.TopicName = "/a/b/c"
	pm.Payload = []byte{0xBE, 0xEF, 0xED}
	pm.MessageID = 91
	key := inboundKeyFromMID(pm.MessageID)
	m.Put(key, pm)

	if len(m.messages) != 1 {
		t.Fatalf("message not in store")
	}
}

func Test_MemoryStore_Get(t *testing.T) {
	m := NewMemoryStore()
	m.Open()
	pm := packets.NewControlPacket(packets.Publish).(*packets.PublishPacket)
	pm.Qos = 1
	pm.TopicName = "/a/b/c"
	pm.Payload = []byte{0xBE, 0xEF, 0xED}
	pm.MessageID = 120

	key := outboundKeyFromMID(pm.MessageID)
	m.Put(key, pm)

	if len(m.messages) != 1 {
		t.Fatalf("message not in store")
	}

	exp := []byte{
		/* msg type */
		0x32, // qos 1

		/* remlen */
		0x0d,

		/* topic, msg id in varheader */
		0x00, // length of topic
		0x06,
		0x2F, // /
		0x61, // a
		0x2F, // /
		0x62, // b
		0x2F, // /
		0x63, // c

		/* msg id (is always 2 bytes) */
		0x00,
		0x78,

		/*payload */
		0xBE,
		0xEF,
		0xED,
	}

	msg := m.Get(key)

	if msg == nil {
		t.Fatalf("message not retreived from store")
	}

	var buf bytes.Buffer
	if err := msg.Write(&buf); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(exp, buf.Bytes()) {
		t.Fatalf("message from store not same as what went in")
	}
}

func Test_MemoryStore_Del(t *testing.T) {
	m := NewMemoryStore()
	m.Open()

	pm := packets.NewControlPacket(packets.Publish).(*packets.PublishPacket)
	pm.Qos = 1
	pm.TopicName = "/a/b/c"
	pm.Payload = []byte{0xBE, 0xEF, 0xED}
	pm.MessageID = 17

	key := outboundKeyFromMID(pm.MessageID)

	m.Put(key, pm)

	if len(m.messages) != 1 {
		t.Fatalf("message not in store")
	}

	m.Del(key)

	if len(m.messages) != 0 {
		t.Fatalf("message still exists after deletion")
	}
}
