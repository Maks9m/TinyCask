package compactor

import (
	"bytes"
	"context"
	"fmt"

	"github.com/Maks9m/TinyCask/internal/index"
	"github.com/Maks9m/TinyCask/internal/storage"
)

// copyWindow is step 2 of ARCHITECTURE §5.5 (DD 2.5.2): it scans the window
// in replay order and appends, with one Write each and in the same order:
//
//   - a PUT iff KeyDir points at exactly its (FileID, ValueOffset); it gets
//     a pending swap;
//   - a tombstone iff its key is absent from KeyDir and the window has no
//     clean predecessors: an older PUT of the key outside the window may
//     still be on disk, and without the tombstone it would come back at
//     recovery. No swap: KeyDir holds nothing for the key.
//
// Everything else is dropped. Every copy gets a hint entry carrying its
// Type, in file order (DD 2.2.2). ctx is checked before every record. An
// empty output is fine: the caller still commits it.
func copyWindow(ctx context.Context, job Job, out *storage.CompactOutput, hint *storage.HintWriter) (Result, []index.Swap, error) {
	var (
		res     Result
		pending []index.Swap
	)
	for _, id := range job.Inputs {
		sc, size, err := job.Store.NewFileScanner(id, storage.ScanOptions{ChunkSize: job.ScanChunkSize})
		if err != nil {
			return res, nil, fmt.Errorf("compactor: scan file %d: %w", id, err)
		}
		res.InputBytes += size
		for sc.Next() {
			if err := ctx.Err(); err != nil {
				return res, nil, fmt.Errorf("compactor: %w", err)
			}
			rec := sc.Record()
			cur, inKeyDir := job.Index.Get(rec.Key)
			switch {
			case rec.Type == storage.TypePut:
				if !inKeyDir || !index.SameRecord(cur, index.Entry{FileID: id, ValueOffset: sc.ValueOffset()}) {
					continue
				}
				item, err := copyPut(job.Output, out, hint, rec, cur)
				if err != nil {
					return res, nil, err
				}
				pending = append(pending, item)
				res.Copied++
			case !inKeyDir && !job.CleanPredecessors:
				n, err := copyTombstone(out, hint, rec)
				if err != nil {
					return res, nil, err
				}
				res.Tombstones++
				res.TombBytes += n
			}
		}
		if err := sc.Err(); err != nil {
			return res, nil, fmt.Errorf("compactor: scan file %d: %w", id, err)
		}
	}
	res.OutputBytes = out.Size()
	return res, pending, nil
}

// copyPut re-encodes a live PUT (same bytes: the format is deterministic),
// appends it with its hint entry and returns the swap that points its key
// at the copy. The hint and the swap carry the same entry, so a KeyDir
// built from the hint equals the one the swap builds (DD 3.4, property 7).
func copyPut(output uint32, out *storage.CompactOutput, hint *storage.HintWriter, rec storage.Record, cur index.Entry) (index.Swap, error) {
	off, err := appendRecord(out, rec)
	if err != nil {
		return index.Swap{}, err
	}
	item := index.Swap{
		// Clone: the record aliases the scanner's buffer.
		Key:  bytes.Clone(rec.Key),
		From: cur,
		To: index.Entry{
			FileID:      output,
			ValueSize:   cur.ValueSize,
			ValueOffset: storage.ValueOffset(off, len(rec.Key)),
			Timestamp:   rec.Timestamp,
		},
	}
	err = hint.Add(storage.HintEntry{
		Key:         item.Key,
		Timestamp:   item.To.Timestamp,
		Type:        storage.TypePut,
		ValueSize:   item.To.ValueSize,
		ValueOffset: item.To.ValueOffset,
	})
	if err != nil {
		return index.Swap{}, fmt.Errorf("compactor: hint: %w", err)
	}
	return item, nil
}

// copyTombstone appends a kept tombstone with its hint entry and returns
// its size, for the output's Tomb counter (DD 2.5). Its ValueOffset is
// where its empty value starts (DD 2.2.2).
func copyTombstone(out *storage.CompactOutput, hint *storage.HintWriter, rec storage.Record) (int64, error) {
	off, err := appendRecord(out, rec)
	if err != nil {
		return 0, err
	}
	err = hint.Add(storage.HintEntry{
		Key:         rec.Key, // Add copies it into the hint buffer
		Timestamp:   rec.Timestamp,
		Type:        storage.TypeDelete,
		ValueOffset: storage.ValueOffset(off, len(rec.Key)),
	})
	if err != nil {
		return 0, fmt.Errorf("compactor: hint: %w", err)
	}
	return storage.RecordSize(len(rec.Key), 0), nil
}

// appendRecord encodes rec into one frame and appends it with one Write.
func appendRecord(out *storage.CompactOutput, rec storage.Record) (int64, error) {
	frame, err := storage.Encode(rec)
	if err != nil {
		return 0, fmt.Errorf("compactor: encode: %w", err)
	}
	off, err := out.Append(frame)
	if err != nil {
		return 0, fmt.Errorf("compactor: %w", err)
	}
	return off, nil
}
