// Copyright openbkn.ai
//
// Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

package notify

import (
	"context"
	"sync"
)

// Recorder is a Publisher for unit tests. It checks every call by the same
// rules as the real one and keeps what passed, so a test can assert which
// notifications a code path sends and that they are valid.
type Recorder struct {
	source string

	mu        sync.Mutex
	published []Notification
	closed    []Closed
}

// Closed is one recorded CloseReminder call. Recipients is nil when it closed
// for everyone.
type Closed struct {
	DedupKey   string
	Recipients []string
}

// NewRecorder returns a Recorder publishing as source.
func NewRecorder(source string) *Recorder {
	return &Recorder{source: source}
}

func (r *Recorder) Publish(_ context.Context, n Notification) error {
	n, err := prepare(r.source, n)
	if err != nil {
		return err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.published = append(r.published, n)
	return nil
}

func (r *Recorder) CloseReminder(_ context.Context, dedupKey string, opts ...CloseOption) error {
	recipients, err := prepareClose(r.source, dedupKey, opts)
	if err != nil {
		return err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.closed = append(r.closed, Closed{DedupKey: dedupKey, Recipients: recipients})
	return nil
}

func (r *Recorder) Shutdown(context.Context) error { return nil }

// Published returns the notifications published so far, after truncation.
func (r *Recorder) Published() []Notification {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]Notification(nil), r.published...)
}

// Closed returns the CloseReminder calls so far.
func (r *Recorder) Closed() []Closed {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]Closed(nil), r.closed...)
}
