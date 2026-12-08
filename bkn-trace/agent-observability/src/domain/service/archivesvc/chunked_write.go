// Copyright (c) 2026 OpenBKN
// SPDX-License-Identifier: LicenseRef-OpenBKN
// Licensed under the OpenBKN License, a modified Apache 2.0 with Additional
// Conditions. See LICENSE-OPENBKN.txt in the repository root for the full text.

package archivesvc

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/openbkn-ai/bkn-foundry/bkn-trace/agent-observability/src/domain/valueobject/observabilityvo"
)

// ErrArchiveObjectMissing indicates a definitive object-store 404. Other read
// errors must not be interpreted as permission to overwrite an object.
var ErrArchiveObjectMissing = errors.New("archive object does not exist")

type ChunkObjectStore interface {
	ReadStore
	PutArchiveObject(context.Context, string, []byte) error
}

// WriteChunkedTrace stages a complete single-interaction JSONL stream. A
// restart under the archive kind lock with the same job key reuses matching objects and fails closed if
// the input changed. It does not transition the SQL job or clean up sources.
func WriteChunkedTrace(ctx context.Context, store ChunkObjectStore, job Job, input io.Reader) (string, error) {
	if store == nil || job.ID == "" || strings.ContainsAny(job.ID, "/\\") ||
		job.Kind != observabilityvo.ArchiveKindTrace || job.CandidateCount != 1 ||
		len(job.CandidateIDs) != 1 || job.CandidateIDs[0] == "" ||
		!strings.HasSuffix(job.ManifestRef, "/"+job.ID+"/manifest.json") {
		return "", errors.New("invalid chunked trace archive job")
	}
	manifest := archiveManifest{Format: chunkedTraceArchiveV1, JobID: job.ID, Kind: job.Kind, Count: 1}
	prefix := strings.TrimSuffix(job.ManifestRef, "manifest.json")
	bundleHash := sha256.New()
	buffer := make([]byte, maxArchiveChunkBytes)
	var lastByte byte
	for {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		count, err := readTraceArchiveChunk(input, buffer)
		if err != nil && err != io.EOF {
			return "", err
		}
		if count == 0 {
			break
		}
		if len(manifest.Chunks) == maxArchiveChunks {
			return "", ErrArchivePayloadTooLarge
		}
		data := buffer[:count]
		lastByte = data[count-1]
		digest := sha256.Sum256(data)
		key := archiveChunkKey(prefix, len(manifest.Chunks))
		if err := putVerifiedArchiveObject(ctx, store, key, data, digest); err != nil {
			return "", fmt.Errorf("stage archive chunk: %w", err)
		}
		manifest.Chunks = append(manifest.Chunks, archiveChunk{Size: count, Hash: hex.EncodeToString(digest[:])})
		manifest.Size += int64(count)
		_, _ = bundleHash.Write(data)
		if err == io.EOF {
			break
		}
	}
	if lastByte != '\n' {
		return "", errors.New("trace archive stream did not end with a complete JSONL record")
	}
	manifest.Hash = hex.EncodeToString(bundleHash.Sum(nil))
	// Validate against a copy representing the future verified state. The saved
	// job must remain in its staging state until the caller commits the result.
	verified := job
	verified.Status = observabilityvo.ArchiveStatusCleanupIncomplete
	if err := manifest.validateChunked(verified); err != nil {
		return "", err
	}
	raw, err := json.Marshal(manifest)
	if err != nil {
		return "", err
	}
	if err := putVerifiedArchiveObject(ctx, store, job.ManifestRef, raw, sha256.Sum256(raw)); err != nil {
		return "", fmt.Errorf("stage archive manifest: %w", err)
	}
	// Verify the full ordered assembly from the published manifest. The caller
	// can now durably bind cleanup to its digest.
	published, err := readArchiveManifest(ctx, store, verified)
	if err != nil {
		return "", err
	}
	if published.Hash != manifest.Hash || published.Size != manifest.Size {
		return "", errors.New("published archive differs from staged content")
	}
	if _, err := io.Copy(io.Discard, newChunkedArchiveReader(ctx, store, job, published)); err != nil {
		return "", err
	}
	return manifest.Hash, nil
}

func putVerifiedArchiveObject(ctx context.Context, store ChunkObjectStore, key string, content []byte, digest [sha256.Size]byte) error {
	existing, err := readArchiveObject(ctx, store, key, len(content))
	if errors.Is(err, ErrArchiveObjectMissing) {
		if err := store.PutArchiveObject(ctx, key, content); err != nil {
			return err
		}
		existing, err = readArchiveObject(ctx, store, key, len(content))
	}
	if err != nil {
		return err
	}
	if len(existing) != len(content) || sha256.Sum256(existing) != digest {
		return errors.New("archive object conflicts with staged content")
	}
	return nil
}

// A short EOF ends a valid stream. A producer's io.ErrUnexpectedEOF or any
// other error must remain distinguishable from a short final chunk.
func readTraceArchiveChunk(input io.Reader, target []byte) (int, error) {
	var total int
	for total < len(target) {
		n, err := input.Read(target[total:])
		total += n
		if err != nil {
			return total, err
		}
		if n == 0 {
			return total, io.ErrNoProgress
		}
	}
	return total, nil
}
