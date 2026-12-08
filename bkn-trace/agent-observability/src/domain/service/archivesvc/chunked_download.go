// Copyright (c) 2026 OpenBKN
// SPDX-License-Identifier: LicenseRef-OpenBKN
// Licensed under the OpenBKN License, a modified Apache 2.0 with Additional
// Conditions. See LICENSE-OPENBKN.txt in the repository root for the full text.

package archivesvc

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"io"
	"strings"

	"github.com/openbkn-ai/bkn-foundry/bkn-trace/agent-observability/src/domain/valueobject/observabilityvo"
)

const (
	chunkedTraceArchiveV1 = "trace-jsonl-chunks-v1"
	maxArchiveChunkBytes  = 4 << 20
	maxArchiveChunks      = 256
)

type archiveChunk struct {
	Size int    `json:"byte_length"`
	Hash string `json:"sha256"`
}

func openArchiveDownload(ctx context.Context, store ReadStore, job Job) (Download, error) {
	raw, err := readArchiveObject(ctx, store, job.ManifestRef, 64<<10)
	if err != nil {
		return Download{}, fmt.Errorf("read archive manifest: %w", err)
	}
	var manifest archiveManifest
	if err := json.Unmarshal(raw, &manifest); err != nil {
		return Download{}, errors.New("archive manifest is invalid")
	}
	if manifest.Format == "" {
		// Legacy download manifests may contain only data_key.
		if manifest.DataKey == "" {
			return Download{}, errors.New("archive manifest is invalid")
		}
		content, err := store.Read(ctx, manifest.DataKey)
		if err != nil {
			return Download{}, fmt.Errorf("read archive data: %w", err)
		}
		return Download{Content: content, Kind: job.Kind}, nil
	}
	if err := manifest.validateChunked(job); err != nil {
		return Download{}, err
	}
	reader := newChunkedArchiveReader(ctx, store, job, manifest)
	// A malformed or missing first object can still be reported as an HTTP error.
	if err := reader.loadChunk(); err != nil {
		return Download{}, err
	}
	return Download{Content: io.NopCloser(reader), Kind: job.Kind, Size: manifest.Size}, nil
}

func (manifest archiveManifest) validateChunked(job Job) error {
	if manifest.Format != chunkedTraceArchiveV1 {
		return errors.New("unsupported archive manifest format")
	}
	if job.Status != observabilityvo.ArchiveStatusCompleted && job.Status != observabilityvo.ArchiveStatusCleanupIncomplete {
		return errors.New("archive is not verified for reading")
	}
	if job.ID == "" || strings.ContainsAny(job.ID, "/\\") ||
		!strings.HasSuffix(job.ManifestRef, "/"+job.ID+"/manifest.json") ||
		job.Kind != observabilityvo.ArchiveKindTrace || manifest.Kind != job.Kind ||
		manifest.JobID != job.ID || manifest.Count != 1 || job.CandidateCount != 1 ||
		manifest.DataKey != "" || !validArchiveHash(manifest.Hash) ||
		len(manifest.Chunks) == 0 || len(manifest.Chunks) > maxArchiveChunks {
		return errors.New("chunked archive manifest identity or shape mismatch")
	}
	if job.BatchProgress != nil && job.BatchProgress.ChunkedSHA256 != "" && manifest.Hash != job.BatchProgress.ChunkedSHA256 {
		return errors.New("chunked archive checksum differs from the saved checkpoint")
	}
	var size int64
	for _, chunk := range manifest.Chunks {
		if chunk.Size <= 0 || chunk.Size > maxArchiveChunkBytes || !validArchiveHash(chunk.Hash) {
			return errors.New("invalid archive chunk metadata")
		}
		size += int64(chunk.Size)
	}
	if size != manifest.Size {
		return errors.New("chunked archive length mismatch")
	}
	return nil
}

func validArchiveHash(value string) bool {
	if len(value) != sha256.Size*2 || value != strings.ToLower(value) {
		return false
	}
	_, err := hex.DecodeString(value)
	return err == nil
}

type chunkedArchiveReader struct {
	ctx      context.Context
	store    ReadStore
	prefix   string
	manifest archiveManifest
	hash     hash.Hash
	buffer   bytes.Reader
	next     int
	err      error
}

func newChunkedArchiveReader(ctx context.Context, store ReadStore, job Job, manifest archiveManifest) *chunkedArchiveReader {
	return &chunkedArchiveReader{
		ctx: ctx, store: store, prefix: strings.TrimSuffix(job.ManifestRef, "manifest.json"),
		manifest: manifest, hash: sha256.New(),
	}
}

func (reader *chunkedArchiveReader) Read(output []byte) (int, error) {
	if len(output) == 0 {
		return 0, nil
	}
	if reader.buffer.Len() == 0 && reader.err == nil {
		reader.err = reader.loadChunk()
	}
	if reader.err != nil {
		return 0, reader.err
	}
	return reader.buffer.Read(output)
}

func (reader *chunkedArchiveReader) loadChunk() error {
	if reader.next == len(reader.manifest.Chunks) {
		return io.EOF
	}
	chunk := reader.manifest.Chunks[reader.next]
	key := archiveChunkKey(reader.prefix, reader.next)
	data, err := readArchiveObject(reader.ctx, reader.store, key, chunk.Size)
	if err != nil {
		return err
	}
	digest := sha256.Sum256(data)
	if len(data) != chunk.Size || hex.EncodeToString(digest[:]) != chunk.Hash {
		return errors.New("archive chunk checksum or length mismatch")
	}
	_, _ = reader.hash.Write(data)
	reader.next++
	// Hold the final chunk until the assembled bundle digest is verified.
	if reader.next == len(reader.manifest.Chunks) && hex.EncodeToString(reader.hash.Sum(nil)) != reader.manifest.Hash {
		return errors.New("archive bundle checksum mismatch")
	}
	reader.buffer.Reset(data)
	return nil
}

func archiveChunkKey(prefix string, index int) string {
	return fmt.Sprintf("%schunks/%06d", prefix, index+1)
}
