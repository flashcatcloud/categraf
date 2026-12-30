//go:build !no_logs

// Package spool stores bounded, ordered batches of already encoded logs.
// It is independent of the file registry and does not start any workers.
package spool

import (
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"slices"
)

const (
	MaxBatchBytes = 4 << 20
	MaxRecords    = 1024
	maxTargets    = 8
)

// ID is a stable non-secret identity, never an index in the live registry.
// Policy must bind source, processing policy and effective topic. Targets
// must bind logical names to their cluster and authorization domain.
type ID [32]byte

// Batch groups consecutive records with the same policy and recipients.
// Records are immutable final wire payloads, not raw input or credentials.
type Batch struct {
	Policy  ID
	Targets []ID
	Records [][]byte
}

var (
	ErrInvalid  = errors.New("invalid log spool batch")
	ErrTooLarge = errors.New("log spool batch exceeds limit")
	ErrCorrupt  = errors.New("invalid log spool data")
	crcTable    = crc32.MakeTable(crc32.Castagnoli)
)

func validIDs(policy ID, targets []ID) bool {
	if policy == (ID{}) || len(targets) == 0 || len(targets) > maxTargets {
		return false
	}
	for i, id := range targets {
		if id == (ID{}) || slices.Contains(targets[:i], id) {
			return false
		}
	}
	return true
}

// HeaderSize excludes the four-byte length prefix of each record.
func HeaderSize(targets int) int { return 1 + len(ID{})*(1+targets) }

func (b Batch) size() (int, error) {
	if !validIDs(b.Policy, b.Targets) || len(b.Records) == 0 || len(b.Records) > MaxRecords {
		return 0, ErrInvalid
	}
	n := HeaderSize(len(b.Targets))
	for _, record := range b.Records {
		if len(record) == 0 {
			return 0, ErrInvalid
		}
		if len(record) > MaxBatchBytes-n-4 {
			return 0, ErrTooLarge
		}
		n += 4 + len(record)
	}
	return n, nil
}

func (b Batch) encode(size int) []byte {
	data := make([]byte, 0, size)
	data = append(data, byte(len(b.Targets)))
	data = append(data, b.Policy[:]...)
	for _, id := range b.Targets {
		data = append(data, id[:]...)
	}
	for _, record := range b.Records {
		data = binary.BigEndian.AppendUint32(data, uint32(len(record)))
		data = append(data, record...)
	}
	return data
}

// The pending bits refer to the immutable order in this batch. Include
// both sequence and progress in the checksum so a damaged name cannot
// silently reorder batches or skip an unacknowledged destination.
func filename(seq uint64, pending uint8, data []byte) string {
	var meta [9]byte
	binary.BigEndian.PutUint64(meta[:], seq)
	meta[8] = pending
	sum := crc32.Update(crc32.Checksum(data, crcTable), crcTable, meta[:])
	return fmt.Sprintf("v1-%016x-%02x-%08x.batch", seq, pending, sum)
}

func decode(data []byte, pending uint8) (Batch, error) {
	var b Batch
	if len(data) == 0 || len(data) > MaxBatchBytes {
		return Batch{}, ErrCorrupt
	}
	n := int(data[0])
	if n == 0 || n > maxTargets || pending == 0 || pending>>n != 0 || len(data) < 1+(n+1)*len(b.Policy) {
		return Batch{}, ErrCorrupt
	}
	data = data[1:]
	b.Policy = ID(data)
	data = data[len(b.Policy):]
	for range n {
		b.Targets = append(b.Targets, ID(data))
		data = data[len(b.Policy):]
	}
	if !validIDs(b.Policy, b.Targets) {
		return Batch{}, ErrCorrupt
	}
	for len(data) > 0 {
		if len(data) < 4 || len(b.Records) == MaxRecords {
			return Batch{}, ErrCorrupt
		}
		size := binary.BigEndian.Uint32(data)
		data = data[4:]
		if size == 0 || size > uint32(len(data)) {
			return Batch{}, ErrCorrupt
		}
		b.Records = append(b.Records, data[:size:size])
		data = data[size:]
	}
	if len(b.Records) == 0 {
		return Batch{}, ErrCorrupt
	}
	return b, nil
}
