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
	"fmt"
	"log/slog"
	"os"
	"path"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/eclipse/paho.mqtt.golang/packets"
)

const (
	msgExt     = ".msg"
	tmpExt     = ".tmp"
	corruptExt = ".CORRUPT"
	// writeTestFile is the name of the temporary file written, read back and removed by Open()
	// to confirm the store directory is usable. The leading dot and reserved name avoid any
	// clash with real message files (whose keys have the form "i.<id>"/"o.<id>").
	writeTestFile = ".paho-write-test" + tmpExt

	// sequenceIndexName is the file that records the write order of the messages. Messages keep
	// their canonical "<key>.msg" names, so a store written by this version can still be read by
	// older releases (which take the filename stem as the key). The index is auxiliary: a missing
	// or unreadable index only loses the strict ordering, never a message.
	sequenceIndexName = ".paho-sequence"
)

// FileStore implements the store interface using the filesystem to provide
// true persistence, even across client failure. This is designed to use a
// single directory per running client. If you are running multiple clients
// on the same filesystem, you will need to be careful to specify unique
// store directories for each.
type FileStore struct {
	sync.RWMutex
	directory string
	opened    bool
	logger    *slog.Logger

	// sequences maps a message key to its write order. It is loaded by Open() and updated by
	// Put/Del/Reset while the store's write lock is held. Keys without an entry (files written by
	// an older release or by another process) fall back to the file modification time.
	sequences map[string]uint64
	// lastSequence is the highest sequence recorded in the index. The next write uses
	// lastSequence+1, so a store reopened after a restart keeps writing in order.
	lastSequence uint64
}

// storedFile describes one persisted message file.
type storedFile struct {
	key      string
	name     string
	sequence uint64
	// modified is only set for messages without a sequence, where it provides a best-effort
	// order for files written before the sequence index existed.
	modified time.Time
}

// NewFileStore will create a new FileStore which stores its messages in the
// directory provided.
func NewFileStore(directory string) *FileStore {
	store := &FileStore{
		directory: directory,
		opened:    false,
		logger:    noopSLogger,
		sequences: make(map[string]uint64),
	}
	return store
}

// NewFileStoreEx will create a new FileStore which stores its messages in the
// directory provided, using the provided logger.
func NewFileStoreEx(directory string, logger *slog.Logger) *FileStore {
	if logger == nil {
		logger = noopSLogger
	}
	store := &FileStore{
		directory: directory,
		opened:    false,
		logger:    logger,
		sequences: make(map[string]uint64),
	}
	return store
}

// Open will allow the FileStore to be used.
func (store *FileStore) Open() {
	store.Lock()
	defer store.Unlock()
	// if no store directory was specified in ClientOpts, by default use the
	// current working directory
	if store.directory == "" {
		store.directory, _ = os.Getwd()
	}

	// if store dir exists, great, otherwise, create it
	if !exists(store.directory) {
		perms := os.FileMode(0770)
		merr := os.MkdirAll(store.directory, perms)
		chkerr(merr)
	}

	// Verify that the directory can actually be written to, read from and have files removed.
	// Doing this once, at startup, means configuration problems (most commonly insufficient
	// permissions) surface immediately - when they are easy to notice and correct - rather than
	// later as a panic in the middle of an operation or as silent message loss on a long-running,
	// unattended client. This mirrors the approach taken by the v5 client. The Store interface
	// does not allow Open to return an error, so we fail fast by panicking if the directory is
	// unusable. See https://github.com/eclipse-paho/paho.mqtt.golang/issues/720.
	verifyReadWrite(store.directory)

	// Load the write order recorded by earlier runs so All() does not depend on timestamps and the
	// next write continues after the highest sequence instead of reusing one.
	store.sequences, store.lastSequence = readSequenceIndex(store.directory, store.logger)

	store.opened = true
	store.logger.Debug("store is opened", slog.String("directory", store.directory), slog.String("component", string(STR)))
}

// Close will disallow the FileStore from being used.
func (store *FileStore) Close() {
	store.Lock()
	defer store.Unlock()
	store.opened = false
	store.logger.Debug("store is closed", slog.String("component", string(STR)))
}

// Put will put a message into the store, associated with the provided
// key value.
func (store *FileStore) Put(key string, m packets.ControlPacket) {
	store.Lock()
	defer store.Unlock()
	if !store.opened {
		store.logger.Error("Trying to use file store, but not open", slog.String("component", string(STR)))
		return
	}
	name := store.write(key, m)
	store.logger.Debug("message stored", slog.String("key", key), slog.String("file", name), slog.String("component", string(STR)))
}

// Get will retrieve a message from the store, the one associated with
// the provided key value.
func (store *FileStore) Get(key string) packets.ControlPacket {
	store.Lock()
	defer store.Unlock()
	if !store.opened {
		store.logger.Error("trying to use file store, but not open", slog.String("component", string(STR)))
		return nil
	}
	filepath := fullpath(store.directory, key)
	mfile, oerr := os.Open(filepath)
	if oerr != nil {
		if os.IsNotExist(oerr) {
			return nil
		}
		// The file exists but cannot be opened (for example a permissions problem after the file
		// was written by a different user). Open() verifies the directory is usable at startup, so
		// treat this as a problem with this individual file: archive it out of the way and carry on
		// rather than panicking and bringing down a (potentially long-running, unattended) client.
		// See https://github.com/eclipse-paho/paho.mqtt.golang/issues/720.
		store.archive(key, filepath, oerr)
		return nil
	}
	msg, rerr := packets.ReadPacket(mfile)
	chkerr(mfile.Close())

	// Message was unreadable, return nil
	if rerr != nil {
		store.archive(key, filepath, rerr)
		return nil
	}
	return msg
}

// All will provide a list of all of the keys associated with messages
// currently residing in the FileStore.
func (store *FileStore) All() []string {
	store.RLock()
	defer store.RUnlock()
	return store.all()
}

// Del will remove the persisted message associated with the provided
// key from the FileStore.
func (store *FileStore) Del(key string) {
	store.Lock()
	defer store.Unlock()
	store.del(key)
}

// Reset will remove all persisted messages from the FileStore.
func (store *FileStore) Reset() {
	store.Lock()
	defer store.Unlock()
	store.logger.Info("FileStore Reset", slog.String("component", string(STR)))
	messages := scanStore(store.directory, store.sequences, store.logger)
	for _, message := range messages {
		filepath := path.Join(store.directory, message.name)
		if rerr := os.Remove(filepath); rerr != nil && !os.IsNotExist(rerr) {
			chkerr(rerr)
		}
	}
	store.sequences = make(map[string]uint64)
	store.lastSequence = 0
	if rerr := os.Remove(path.Join(store.directory, sequenceIndexName)); rerr != nil && !os.IsNotExist(rerr) {
		chkerr(rerr)
	}
}

// archive moves a message file that cannot be read out of the way and forgets it. The index entry
// is only dropped when the move succeeds: if the file stays where it is, Get/Del must still be
// able to find it so a later Del (or a fixed filesystem) can remove it.
// lockless: callers hold the write lock.
func (store *FileStore) archive(key, filepath string, cause error) {
	newpath := filepath + corruptExt
	store.logger.Error("stored message is unreadable; archiving and skipping",
		slog.String("error", cause.Error()), slog.String("archived at", newpath), slog.String("component", string(STR)))
	if err := os.Rename(filepath, newpath); err != nil {
		store.logger.Error("failed to archive unreadable file", slog.String("error", err.Error()), slog.String("component", string(STR)))
		return
	}
	if _, ok := store.sequences[key]; ok {
		delete(store.sequences, key)
		if err := store.writeSequenceIndex(); err != nil {
			store.logger.Warn("failed to update the sequence index",
				slog.String("error", err.Error()), slog.String("component", string(STR)))
		}
	}
}

// lockless
func (store *FileStore) all() []string {
	if !store.opened {
		store.logger.Error("trying to use file store, but not open", slog.String("component", string(STR)))
		return nil
	}

	// Re-read the directory so files created or removed by another process after Open are
	// reflected. Messages keep their canonical names, so Get can read them without an index.
	messages := scanStore(store.directory, store.sequences, store.logger)
	ordered := make([]storedFile, 0, len(messages))
	for _, msg := range messages {
		ordered = append(ordered, msg)
	}
	sort.Slice(ordered, func(i, j int) bool { return lessStored(ordered[i], ordered[j]) })

	keys := make([]string, len(ordered))
	for i := range ordered {
		keys[i] = ordered[i].key
		store.logger.Debug("file in All()", slog.String("name", ordered[i].name), slog.String("component", string(STR)))
	}
	return keys
}

// lockless
func (store *FileStore) del(key string) {
	if !store.opened {
		store.logger.Error("trying to use file store, but not open", slog.String("component", string(STR)))
		return
	}
	filepath := fullpath(store.directory, key)
	if !exists(filepath) {
		store.logger.Info("store could not delete key", slog.String("key", key), slog.String("component", string(STR)))
		return
	}
	store.logger.Debug("store delete key", slog.String("key", key), slog.String("filepath", filepath), slog.String("component", string(STR)))
	rerr := os.Remove(filepath)
	if rerr != nil && !os.IsNotExist(rerr) {
		chkerr(rerr)
	}
	if _, ok := store.sequences[key]; ok {
		delete(store.sequences, key)
		chkerr(store.writeSequenceIndex())
	}
	store.logger.Debug("del msg", slog.String("key", key), slog.String("component", string(STR)))
}

// write persists m under the key's canonical name and records its write order. The new file is
// written under a temporary name and renamed over the old one, so a crash never leaves a
// half-written message under its final name and readers never observe two files for one key.
// lockless: Put holds the store's write lock.
func (store *FileStore) write(key string, m packets.ControlPacket) string {
	sequence := store.nextSequence()
	name := key + msgExt
	temppath := tmppath(store.directory, "."+name)
	f, err := os.Create(temppath)
	chkerr(err)
	werr := m.Write(f)
	if werr != nil {
		_ = f.Close()
		_ = os.Remove(temppath)
		chkerr(werr)
	}
	chkerr(f.Close())
	if rerr := os.Rename(temppath, path.Join(store.directory, name)); rerr != nil {
		_ = os.Remove(temppath)
		chkerr(rerr)
	}

	store.sequences[key] = sequence
	chkerr(store.writeSequenceIndex())
	return name
}

// nextSequence reserves the next sequence number. Gaps are harmless if the following write fails.
func (store *FileStore) nextSequence() uint64 {
	store.lastSequence++
	return store.lastSequence
}

// writeSequenceIndex replaces the index atomically so a crash leaves either the previous or the
// new order, never a partially written one.
// lockless: callers hold the write lock.
func (store *FileStore) writeSequenceIndex() error {
	keys := make([]string, 0, len(store.sequences))
	for key := range store.sequences {
		keys = append(keys, key)
	}
	sort.Strings(keys)

	var content strings.Builder
	for _, key := range keys {
		fmt.Fprintf(&content, "%d %s\n", store.sequences[key], key)
	}

	temppath := path.Join(store.directory, sequenceIndexName+tmpExt)
	if err := os.WriteFile(temppath, []byte(content.String()), 0600); err != nil {
		return err
	}
	if err := os.Rename(temppath, path.Join(store.directory, sequenceIndexName)); err != nil {
		_ = os.Remove(temppath)
		return err
	}
	return nil
}

// readSequenceIndex loads the recorded write order. Entries whose message file no longer exists
// are dropped. A missing or unreadable index is not an error: ordering falls back to modification
// time for those messages.
func readSequenceIndex(directory string, logger *slog.Logger) (map[string]uint64, uint64) {
	sequences := make(map[string]uint64)
	data, err := os.ReadFile(path.Join(directory, sequenceIndexName))
	if err != nil {
		if !os.IsNotExist(err) {
			logger.Warn("could not read the sequence index",
				slog.String("error", err.Error()), slog.String("component", string(STR)))
		}
		return sequences, 0
	}

	var lastSequence uint64
	for _, line := range strings.Split(string(data), "\n") {
		sequenceText, key, found := strings.Cut(strings.TrimSpace(line), " ")
		if !found || key == "" {
			continue
		}
		sequence, err := strconv.ParseUint(sequenceText, 10, 64)
		if err != nil || sequence == 0 {
			continue
		}
		if !exists(fullpath(directory, key)) {
			continue
		}
		sequences[key] = sequence
		if sequence > lastSequence {
			lastSequence = sequence
		}
	}
	return sequences, lastSequence
}

// scanStore indexes the messages in directory by key. Files without a recorded sequence (written
// by an older release or by another process) keep their modification time for best-effort
// ordering. Quarantined (".CORRUPT") files are not returned as live messages.
func scanStore(directory string, sequences map[string]uint64, logger *slog.Logger) map[string]storedFile {
	entries, err := os.ReadDir(directory)
	if err != nil {
		chkerr(err)
		return nil
	}
	messages := make(map[string]storedFile, len(entries))
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		name := entry.Name()
		if !strings.HasSuffix(name, msgExt) {
			continue
		}
		key := strings.TrimSuffix(name, msgExt)
		if key == "" {
			continue
		}
		msg := storedFile{key: key, name: name, sequence: sequences[key]}
		if msg.sequence == 0 {
			info, err := entry.Info()
			if err != nil {
				logger.Warn("could not read stored message metadata",
					slog.String("name", name), slog.String("error", err.Error()), slog.String("component", string(STR)))
				continue
			}
			msg.modified = info.ModTime()
		}
		messages[key] = msg
	}
	return messages
}

// lessStored orders messages by sequence; files without one sort first, by modification time.
// Filenames break the remaining ties so the order is deterministic.
func lessStored(a, b storedFile) bool {
	if a.sequence != b.sequence {
		if a.sequence == 0 {
			return true
		}
		if b.sequence == 0 {
			return false
		}
		return a.sequence < b.sequence
	}
	if a.sequence == 0 && !a.modified.Equal(b.modified) {
		return a.modified.Before(b.modified)
	}
	return a.name < b.name
}

func fullpath(store string, key string) string {
	p := path.Join(store, key+msgExt)
	return p
}

func tmppath(store string, key string) string {
	p := path.Join(store, key+tmpExt)
	return p
}

// verifyReadWrite confirms that the store directory is usable by writing, reading back and then
// removing a temporary file. It panics if any of those steps fail. The Store interface does not
// allow Open to return an error, and failing fast at startup (when an operator is most likely to
// notice and fix a misconfiguration) is preferable to discovering the problem later, mid-operation,
// when it may result in lost messages.
func verifyReadWrite(directory string) {
	testpath := path.Join(directory, writeTestFile)
	if err := os.WriteFile(testpath, []byte("test"), 0600); err != nil {
		panic(fmt.Errorf("file store directory %q is not writable: %w", directory, err))
	}
	if _, err := os.ReadFile(testpath); err != nil {
		_ = os.Remove(testpath) // best effort cleanup
		panic(fmt.Errorf("file store directory %q is not readable: %w", directory, err))
	}
	if err := os.Remove(testpath); err != nil {
		panic(fmt.Errorf("file store directory %q does not permit file removal: %w", directory, err))
	}
}

func exists(file string) bool {
	if _, err := os.Stat(file); err != nil {
		if os.IsNotExist(err) {
			return false
		}
		chkerr(err)
	}
	return true
}
