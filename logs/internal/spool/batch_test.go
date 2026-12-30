//go:build !no_logs

package spool

import (
	"errors"
	"testing"
)

func TestBatchLimits(t *testing.T) {
	id := ID{1}
	for _, b := range []Batch{
		{ID{}, []ID{id}, [][]byte{{1}}},
		{id, nil, [][]byte{{1}}},
		{id, []ID{{}}, [][]byte{{1}}},
		{id, []ID{id, id}, [][]byte{{1}}},
		{id, make([]ID, maxTargets+1), [][]byte{{1}}},
		{id, []ID{id}, nil},
		{id, []ID{id}, [][]byte{nil}},
		{id, []ID{id}, make([][]byte, MaxRecords+1)},
	} {
		if _, err := b.size(); !errors.Is(err, ErrInvalid) {
			t.Fatal(err)
		}
	}
	b := Batch{ID{9}, []ID{id}, [][]byte{make([]byte, MaxBatchBytes)}}
	if _, err := b.size(); !errors.Is(err, ErrTooLarge) {
		t.Fatal(err)
	}
	b.Records[0] = b.Records[0][:MaxBatchBytes-1-2*len(id)-4]
	if n, err := b.size(); err != nil || n != MaxBatchBytes {
		t.Fatal(n, err)
	}
}

func FuzzDecode(f *testing.F) {
	b := Batch{ID{1}, []ID{{2}, {3}}, [][]byte{{0, 255}, {3}}}
	n, _ := b.size()
	f.Add(b.encode(n), uint8(3))
	f.Add([]byte{8}, uint8(255))
	f.Fuzz(func(t *testing.T, data []byte, pending uint8) {
		b, err := decode(data, pending)
		if err != nil {
			return
		}
		if size, err := b.size(); err != nil || size != len(data) {
			t.Fatal("accepted invalid batch")
		}
	})
}
