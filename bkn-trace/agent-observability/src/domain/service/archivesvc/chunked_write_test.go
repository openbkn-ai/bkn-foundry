// Copyright (c) 2026 OpenBKN
// SPDX-License-Identifier: LicenseRef-OpenBKN
// Licensed under the OpenBKN License, a modified Apache 2.0 with Additional
// Conditions. See LICENSE-OPENBKN.txt in the repository root for the full text.

package archivesvc

import (
	"bytes"
	"context"
	"errors"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/openbkn-ai/bkn-foundry/bkn-trace/agent-observability/src/domain/valueobject/observabilityvo"
)

type stagedArchiveObjects struct {
	objects map[string][]byte
	writes  map[string]int
}

func (objects *stagedArchiveObjects) Read(_ context.Context, key string) (io.ReadCloser, error) {
	data, ok := objects.objects[key]
	if !ok {
		return nil, ErrArchiveObjectMissing
	}
	return io.NopCloser(bytes.NewReader(data)), nil
}

func (objects *stagedArchiveObjects) PutArchiveObject(_ context.Context, key string, data []byte) error {
	objects.objects[key] = bytes.Clone(data)
	objects.writes[key]++
	return nil
}

type interruptedArchiveStream struct{}

func (interruptedArchiveStream) Read([]byte) (int, error) { return 0, io.ErrUnexpectedEOF }

func TestWriteChunkedTraceResumesAndVerifies(t *testing.T) {
	ctx := context.Background()
	const prefix = "archive/large-trace/"
	job := Job{
		ID: "large-trace", Kind: observabilityvo.ArchiveKindTrace, CandidateCount: 1,
		CandidateIDs: []string{"interaction"}, ManifestRef: prefix + "manifest.json",
		Status: observabilityvo.ArchiveStatusFailed,
	}
	objects := &stagedArchiveObjects{objects: map[string][]byte{}, writes: map[string]int{}}
	line := `{"payload":"` + strings.Repeat("x", 2*maxArchiveChunkBytes) + "\"}\n"
	broken := io.MultiReader(strings.NewReader(line[:maxArchiveChunkBytes]), interruptedArchiveStream{})
	if _, err := WriteChunkedTrace(ctx, objects, job, broken); !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("interrupted stream should fail: %v", err)
	}
	if len(objects.writes) != 1 || objects.writes[prefix+"chunks/000001"] != 1 {
		t.Fatalf("partial stream unexpectedly published: %v", objects.writes)
	}

	digest, err := WriteChunkedTrace(ctx, objects, job, strings.NewReader(line))
	if err != nil || !validArchiveHash(digest) || objects.writes[prefix+"chunks/000001"] != 1 ||
		objects.writes[job.ManifestRef] != 1 {
		t.Fatalf("resume did not reuse its first chunk: %v, %v", objects.writes, err)
	}
	if _, err := WriteChunkedTrace(ctx, objects, job, strings.NewReader(line)); err != nil {
		t.Fatalf("same archive is not idempotent: %v", err)
	}
	for key, writes := range objects.writes {
		if writes != 1 {
			t.Fatalf("retry overwrote %q", key)
		}
	}
	changed := strings.Replace(line, "xxx", "yyy", 1)
	if _, err := WriteChunkedTrace(ctx, objects, job, strings.NewReader(changed)); err == nil {
		t.Fatal("a different snapshot reused an existing archive key")
	}
	job.Status = observabilityvo.ArchiveStatusCompleted
	download, err := openArchiveDownload(ctx, objects, job)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = download.Content.Close() }()
	got, err := io.ReadAll(download.Content)
	if err != nil || string(got) != line {
		t.Fatalf("archive was not recovered byte-for-byte: len=%d, err=%v", len(got), err)
	}
}

type chunkedRunFixture struct {
	*batchSourceFixture
	interrupt      bool
	cleanupBlocked bool
}

func (f *chunkedRunFixture) StreamTraceArchive(_ context.Context, id string, _ time.Time, out io.Writer) (Candidate, error) {
	line := `{"payload":"` + strings.Repeat("x", 2*maxArchiveChunkBytes) + "\"}\n"
	if f.interrupt {
		_, err := io.WriteString(out, line[:maxArchiveChunkBytes])
		return Candidate{}, errors.Join(err, io.ErrUnexpectedEOF)
	}
	_, err := io.WriteString(out, line)
	candidate := f.rows[0]
	candidate.Payload = []byte(`{"frozen":true}`)
	candidate.ID = id
	return candidate, err
}

func (f *chunkedRunFixture) PurgeStreamedTrace(ctx context.Context, candidate Candidate) error {
	if f.cleanupBlocked {
		return errors.New("fixture cleanup interrupted")
	}
	return f.Purge(ctx, observabilityvo.ArchiveKindTrace, []Candidate{candidate})
}

type chunkedRunSource struct {
	TraceBundleSource
	fixture *chunkedRunFixture
}

func (s chunkedRunSource) StreamTraceArchive(ctx context.Context, id string, cutoff time.Time, out io.Writer) (Candidate, error) {
	return s.fixture.StreamTraceArchive(ctx, id, cutoff, out)
}

func (s chunkedRunSource) PurgeStreamedTrace(ctx context.Context, candidate Candidate) error {
	return s.fixture.PurgeStreamedTrace(ctx, candidate)
}

type chunkedRunObjects struct {
	*stagedArchiveObjects
	fixture *batchSourceFixture
}

func (*chunkedRunObjects) WriteAndVerify(context.Context, Job, []Candidate) (string, error) {
	return "", errors.New("unexpected legacy write")
}

func (objects *chunkedRunObjects) TraceArchiveManifestRef(jobID string) string {
	objects.fixture.writtenID = jobID
	return "fixture/" + jobID + "/manifest.json"
}

func TestChunkedTraceWorkerResumesStagingAndRequiresVerifiedCleanup(t *testing.T) {
	ctx := context.Background()
	kind := observabilityvo.ArchiveKindTrace
	fixture := newBatchSourceFixture(t, 1, 1)
	fixture.rows[0].Payload = make([]byte, MaxTraceArchiveCandidateBytes+1)
	source := &chunkedRunFixture{batchSourceFixture: fixture, interrupt: true, cleanupBlocked: true}
	objects := &chunkedRunObjects{stagedArchiveObjects: &stagedArchiveObjects{objects: map[string][]byte{}, writes: map[string]int{}}, fixture: fixture}
	clock := &runClock{now: time.Date(2026, 10, 24, 0, 0, 0, 0, time.UTC)}
	// Exercise the real bounded selector and resume against the same store.
	selector := chunkedRunSource{TraceBundleSource: TraceBundleSource{Core: source}, fixture: source}
	svc := runService(selector, fixture, objects, clock, Options{ChunkedTraceWrites: true})
	run := mustSubmit(t, svc, kind)
	svc.processDue(ctx, kind)
	view := runState(t, svc, run.ID)
	if view.Status != RunRetryWait || len(fixture.rows) != 1 || len(objects.writes) != 1 || fixture.purges != 0 {
		t.Fatalf("interrupted staging touched source or published an archive: %+v", view)
	}

	source.interrupt = false
	clock.now = view.NextAttemptAt.Add(time.Second)
	restarted := runService(svc.source, fixture, objects, clock, Options{ChunkedTraceWrites: true})
	restarted.processDue(ctx, kind)
	view = runState(t, restarted, run.ID)
	job, found := fixture.store.Latest(kind)
	if !found || view.Status != RunRetryWait || view.PendingCleanupCount != 1 || job.BatchProgress.ChunkedSHA256 == "" ||
		job.Status != observabilityvo.ArchiveStatusCleanupIncomplete || objects.writes[archiveChunkKey(strings.TrimSuffix(job.ManifestRef, "manifest.json"), 0)] != 1 {
		t.Fatalf("staging restart did not write a single verified checkpoint: %+v", view)
	}

	key := archiveChunkKey(strings.TrimSuffix(job.ManifestRef, "manifest.json"), 0)
	chunk := objects.objects[key]
	delete(objects.objects, key)
	source.cleanupBlocked = false
	readerOnly := runService(svc.source, fixture, objects, clock, Options{})
	if _, err := readerOnly.RetryCleanup(ctx, job.ID); !errors.Is(err, ErrCleanupVerificationFailed) || fixture.purges != 0 {
		t.Fatalf("cleanup accepted a missing chunk: %v", err)
	}
	objects.objects[key] = chunk
	cleaned, err := readerOnly.RetryCleanup(ctx, job.ID)
	if err != nil || cleaned.Status != observabilityvo.ArchiveStatusCompleted || fixture.purges != 1 || len(fixture.rows) != 0 {
		t.Fatalf("verified cleanup retry failed with writes disabled: status=%v err=%v purges=%d", cleaned.Status, err, fixture.purges)
	}
}
