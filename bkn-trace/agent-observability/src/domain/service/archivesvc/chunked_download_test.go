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
	"fmt"
	"io"
	"testing"

	"github.com/openbkn-ai/bkn-foundry/bkn-trace/agent-observability/src/domain/valueobject/observabilityvo"
)

func traceDownloadFixture(t *testing.T, chunks ...[]byte) (Job, archiveManifest, *fakeDownloadObjectStore) {
	t.Helper()
	job := Job{
		ID: "trace-job", Kind: observabilityvo.ArchiveKindTrace,
		Status: observabilityvo.ArchiveStatusCompleted, CandidateIDs: []string{"trace"},
		CandidateCount: 1, ManifestRef: "archive/trace-job/manifest.json",
	}
	manifest := archiveManifest{Format: chunkedTraceArchiveV1, JobID: job.ID, Kind: job.Kind, Count: 1}
	store := &fakeDownloadObjectStore{objects: make(map[string][]byte)}
	for index, content := range chunks {
		digest := sha256.Sum256(content)
		manifest.Chunks = append(manifest.Chunks, archiveChunk{Size: len(content), Hash: hex.EncodeToString(digest[:])})
		manifest.Size += int64(len(content))
		store.objects[fmt.Sprintf("archive/trace-job/chunks/%06d", index+1)] = content
	}
	digest := sha256.Sum256(bytes.Join(chunks, nil))
	manifest.Hash = hex.EncodeToString(digest[:])
	storeTraceManifest(t, store, job, manifest)
	return job, manifest, store
}

func storeTraceManifest(t *testing.T, store *fakeDownloadObjectStore, job Job, manifest archiveManifest) {
	t.Helper()
	raw, err := json.Marshal(manifest)
	if err != nil {
		t.Fatal(err)
	}
	store.objects[job.ManifestRef] = raw
}

func TestOpenChunkedTraceDownload(t *testing.T) {
	first := append([]byte(`{"payload":"`), bytes.Repeat([]byte("a"), maxArchiveChunkBytes-12)...)
	second := bytes.Repeat([]byte("b"), maxArchiveChunkBytes)
	last := []byte("\"}\n")
	job, manifest, objects := traceDownloadFixture(t, first, second, last)
	jobs := NewMemoryStore()
	if err := jobs.Create(job); err != nil {
		t.Fatal(err)
	}
	service := New(jobs, &fakeSource{}, objects, Options{})
	download, err := service.OpenDownload(context.Background(), job.ID)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = download.Content.Close() }()
	got, err := io.ReadAll(download.Content)
	want := bytes.Join([][]byte{first, second, last}, nil)
	if err != nil || !bytes.Equal(got, want) || download.Size != int64(len(want)) || download.Size <= MaxTraceArchiveCandidateBytes {
		t.Fatalf("download did not reproduce the oversized JSONL: len=%d size=%d err=%v", len(got), download.Size, err)
	}
	if _, err := ReadVerifiedBundle(context.Background(), objects, job, MaxTraceArchiveCandidateBytes); err == nil {
		t.Fatal("chunked archive bypassed the internal reader budget")
	}
	got, err = ReadVerifiedBundle(context.Background(), objects, job, int(manifest.Size))
	if err != nil || !bytes.Equal(got, want) {
		t.Fatalf("internal read did not reproduce the archive: len=%d err=%v", len(got), err)
	}
}

func TestChunkedTraceDownloadRejectsInvalidData(t *testing.T) {
	first, last := []byte(`{"x":`), []byte("1}\n")
	for _, tc := range []struct {
		name           string
		mutate         func(*Job, *archiveManifest, map[string][]byte)
		failDuringRead bool
	}{
		{"unsupported format", func(_ *Job, m *archiveManifest, _ map[string][]byte) { m.Format = "unknown" }, false},
		{"wrong job", func(_ *Job, m *archiveManifest, _ map[string][]byte) { m.JobID = "unrelated" }, false},
		{"unverified job", func(j *Job, _ *archiveManifest, _ map[string][]byte) {
			j.Status = observabilityvo.ArchiveStatusFailed
		}, false},
		{"oversized chunk", func(_ *Job, m *archiveManifest, _ map[string][]byte) { m.Chunks[0].Size = maxArchiveChunkBytes + 1 }, false},
		{"wrong total size", func(_ *Job, m *archiveManifest, _ map[string][]byte) { m.Size++ }, false},
		{"corrupt first chunk", func(_ *Job, _ *archiveManifest, objects map[string][]byte) {
			objects["archive/trace-job/chunks/000001"] = []byte(`{"y":`)
		}, false},
		{"missing last chunk", func(_ *Job, _ *archiveManifest, objects map[string][]byte) {
			delete(objects, "archive/trace-job/chunks/000002")
		}, true},
		{"corrupt final digest", func(_ *Job, m *archiveManifest, _ map[string][]byte) {
			m.Hash = m.Chunks[0].Hash
		}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			job, manifest, store := traceDownloadFixture(t, first, last)
			tc.mutate(&job, &manifest, store.objects)
			storeTraceManifest(t, store, job, manifest)
			download, err := openArchiveDownload(context.Background(), store, job)
			if !tc.failDuringRead {
				if err == nil {
					_ = download.Content.Close()
					t.Fatal("invalid archive was opened")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = download.Content.Close() }()
			got, err := io.ReadAll(download.Content)
			if err == nil || !bytes.Equal(got, first) {
				t.Fatalf("invalid final chunk was released: bytes=%q err=%v", got, err)
			}
		})
	}
}
