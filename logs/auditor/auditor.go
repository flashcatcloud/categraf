//go:build !no_logs

// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package auditor

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"time"

	"flashcat.cloud/categraf/config"
	"flashcat.cloud/categraf/logs/message"
	"flashcat.cloud/categraf/pkg/logx"
)

// DefaultRegistryFilename is the default registry filename
const DefaultRegistryFilename = "registry.json"

const defaultFlushPeriod = 1 * time.Second
const defaultCleanupPeriod = 300 * time.Second

// latest version of the API used by the auditor to retrieve the registry from disk.
const registryAPIVersion = 2

// Registry holds a list of offsets.
type Registry interface {
	GetOffset(identifier string) string
	GetTailingMode(identifier string) string
	// GetEntry returns a copy of one committed entry. Use it when several of
	// its fields are needed together (offset, tailing mode and file identity):
	// separate getters can observe different commits in between.
	GetEntry(identifier string) (RegistryEntry, bool)
}

// A RegistryEntry represents an entry in the registry where we keep track
// of current offsets
type RegistryEntry struct {
	Generation  uint64 `json:"-"` // local to the current process
	LastUpdated time.Time
	Offset      string
	TailingMode string
	// FileID identifies the file Offset belongs to (inode, or volume serial
	// number and file index on Windows). Offsets are keyed by path, so after a
	// rotation it tells whether the path still holds the same file. Optional:
	// registries written by older versions do not have it.
	FileID string `json:",omitempty"`
}

// JSONRegistry represents the registry that will be written on disk
type JSONRegistry struct {
	Version  int
	Registry map[string]RegistryEntry
}

// An Auditor handles messages successfully submitted to the intake
type Auditor interface {
	Registry
	Start()
	Stop()
	Channel() chan *message.Message
	GetAllEntries() map[string]RegistryEntry
}

// A RegistryAuditor is storing the Auditor information using a registry.
type RegistryAuditor struct {
	chansMutex    sync.Mutex
	inputChan     chan *message.Message
	registry      map[string]*RegistryEntry
	registryPath  string
	resume        map[string]RegistryEntry
	registryMutex sync.Mutex
	entryTTL      time.Duration
	done          chan struct{}
}

// New returns an initialized Auditor
func New(runPath string, filename string, ttl time.Duration) *RegistryAuditor {
	return &RegistryAuditor{
		registryPath: filepath.Join(runPath, filename),
		entryTTL:     ttl,
	}
}

// Resume carries acknowledged offsets from the stopped pipeline, even if
// run_path changed or the last registry flush failed.
func (a *RegistryAuditor) Resume(entries map[string]RegistryEntry) {
	a.resume = entries
}

// Resuming reports whether an unchanged file already had an offset in the
// running process. Forced start positions still apply on process startup.
func (a *RegistryAuditor) Resuming(id string, mode string) bool {
	entry, ok := a.resume[id]
	return ok && entry.Offset != "" && entry.TailingMode == mode
}

// Start starts the Auditor
func (a *RegistryAuditor) Start() {
	a.PrepareChannels()
	recovered := a.recoverRegistry()
	for id, entry := range a.resume {
		recovered[id] = &entry
	}
	// The self_metrics collector can already read this auditor during reload.
	a.registryMutex.Lock()
	a.registry = recovered
	a.registryMutex.Unlock()
	a.cleanupRegistry()
	go a.run()
}

// Stop stops the Auditor
func (a *RegistryAuditor) Stop() {
	a.closeChannels()
	a.cleanupRegistry()
	if err := a.flushRegistry(); err != nil {
		logx.Warnf("%v", err)
	}
}

// PrepareChannels lets an idle pipeline connect before the old auditor
// has released the registry. Start alone opens and updates the registry.
func (a *RegistryAuditor) PrepareChannels() {
	a.chansMutex.Lock()
	defer a.chansMutex.Unlock()
	if a.inputChan != nil {
		return
	}
	a.inputChan = make(chan *message.Message, config.ChanSize())
	a.done = make(chan struct{})
}

func (a *RegistryAuditor) closeChannels() {
	a.chansMutex.Lock()
	defer a.chansMutex.Unlock()
	if a.inputChan != nil {
		close(a.inputChan)
	}

	if a.done != nil {
		<-a.done
		a.done = nil
	}
	a.inputChan = nil
}

// Channel returns the channel to use to communicate with the auditor or nil
// if the auditor is currently stopped.
func (a *RegistryAuditor) Channel() chan *message.Message {
	return a.inputChan
}

// GetOffset returns the last committed offset for a given identifier,
// returns an empty string if it does not exist.
func (a *RegistryAuditor) GetOffset(identifier string) string {
	entry, _ := a.GetEntry(identifier)
	return entry.Offset
}

// GetTailingMode returns the last committed offset for a given identifier,
// returns an empty string if it does not exist.
func (a *RegistryAuditor) GetTailingMode(identifier string) string {
	entry, _ := a.GetEntry(identifier)
	return entry.TailingMode
}

// GetEntry returns a copy of the committed entry for identifier, taken under
// the registry lock so its fields come from the same commit. It copies only
// that entry, not the whole registry.
func (a *RegistryAuditor) GetEntry(identifier string) (RegistryEntry, bool) {
	a.registryMutex.Lock()
	defer a.registryMutex.Unlock()
	entry, exists := a.registry[identifier]
	if !exists || entry == nil {
		return RegistryEntry{}, false
	}
	return *entry, true
}

// run keeps up to date the registry depending on different events
func (a *RegistryAuditor) run() {
	cleanUpTicker := time.NewTicker(defaultCleanupPeriod)
	flushTicker := time.NewTicker(defaultFlushPeriod)
	defer func() {
		// clean the context
		cleanUpTicker.Stop()
		flushTicker.Stop()
		a.done <- struct{}{}
	}()

	var fileError sync.Once
	for {
		select {
		case msg, isOpen := <-a.inputChan:
			if !isOpen {
				// inputChan has been closed, no need to update the registry anymore
				return
			}
			// update the registry with new entry
			a.updateRegistry(msg.Origin.Identifier, msg.Origin.Offset, msg.Origin.LogSource.Config.TailingMode, msg.Origin.FileID, msg.Origin.Generation)
		case <-cleanUpTicker.C:
			// remove expired offsets from registry
			a.cleanupRegistry()
		case <-flushTicker.C:
			// saves current registry into disk
			err := a.flushRegistry()
			if err != nil {
				if os.IsPermission(err) || os.IsNotExist(err) {
					fileError.Do(func() {
						logx.Warnf("%v", err)
					})
				} else {
					logx.Errorf("%v", err)
				}
			}
		}
	}
}

// recoverRegistry rebuilds the registry from the state file found at path
func (a *RegistryAuditor) recoverRegistry() map[string]*RegistryEntry {
	mr, err := os.ReadFile(a.registryPath)
	if err != nil {
		if os.IsNotExist(err) {
			logx.Infof("Could not find state file at %q, will start with default offsets", a.registryPath)
		} else {
			logx.Errorf("%v", err)
		}
		return make(map[string]*RegistryEntry)
	}
	r, err := a.unmarshalRegistry(mr)
	if err != nil {
		logx.Errorf("%v", err)
		return make(map[string]*RegistryEntry)
	}
	return r
}

// cleanupRegistry removes expired entries from the registry
func (a *RegistryAuditor) cleanupRegistry() {
	a.registryMutex.Lock()
	defer a.registryMutex.Unlock()
	expireBefore := time.Now().UTC().Add(-a.entryTTL)
	for path, entry := range a.registry {
		if entry.LastUpdated.Before(expireBefore) {
			delete(a.registry, path)
		}
	}
}

// updateRegistry updates the registry entry matching identifier with new the offset and timestamp
func (a *RegistryAuditor) updateRegistry(identifier string, offset string, tailingMode string, fileID string, generation uint64) {
	a.registryMutex.Lock()
	defer a.registryMutex.Unlock()
	if identifier == "" {
		// An empty Identifier means that we don't want to track down the offset
		// This is useful for origins that don't have offsets (networks), or when we
		// specially want to avoid storing the offset
		return
	}
	if prev := a.registry[identifier]; prev != nil && generation != 0 {
		if prev.Generation > generation {
			return
		}
		if prev.Generation == generation && prev.FileID == fileID {
			old, e1 := strconv.ParseInt(prev.Offset, 10, 64)
			next, e2 := strconv.ParseInt(offset, 10, 64)
			if e1 == nil && e2 == nil && next < old {
				return
			}
		}
	}
	a.registry[identifier] = &RegistryEntry{Generation: generation,
		LastUpdated: time.Now().UTC(),
		Offset:      offset,
		TailingMode: tailingMode,
		FileID:      fileID,
	}
}

// readOnlyRegistryCopy returns a read only copy of the registry
func (a *RegistryAuditor) readOnlyRegistryCopy() map[string]RegistryEntry {
	a.registryMutex.Lock()
	defer a.registryMutex.Unlock()
	r := make(map[string]RegistryEntry)
	for path, entry := range a.registry {
		r[path] = *entry
	}
	return r
}

// GetAllEntries returns a read-only copy of all registry entries.
func (a *RegistryAuditor) GetAllEntries() map[string]RegistryEntry {
	return a.readOnlyRegistryCopy()
}

// flushRegistry writes on disk the registry at the given path
func (a *RegistryAuditor) flushRegistry() error {
	r := a.readOnlyRegistryCopy()
	mr, err := a.marshalRegistry(r)
	if err != nil {
		return err
	}
	return os.WriteFile(a.registryPath, mr, 0644)
}

// marshalRegistry marshals a registry
func (a *RegistryAuditor) marshalRegistry(registry map[string]RegistryEntry) ([]byte, error) {
	r := JSONRegistry{
		Version:  registryAPIVersion,
		Registry: registry,
	}
	return json.Marshal(r)
}

// unmarshalRegistry unmarshals a registry
func (a *RegistryAuditor) unmarshalRegistry(b []byte) (map[string]*RegistryEntry, error) {
	var r map[string]any
	err := json.Unmarshal(b, &r)
	if err != nil {
		return nil, err
	}

	return unmarshalRegistry(b)
}
