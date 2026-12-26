// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 kept contributors

package main

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

const maxLogEntries = 20000

// Contact is one recipient.
type Contact struct {
	ID           string            `json:"id"`
	Email        string            `json:"email"`
	Name         string            `json:"name"`
	Tags         []string          `json:"tags"`
	Attributes   map[string]string `json:"attributes"`
	Unsubscribed bool              `json:"unsubscribed"`
	CreatedAt    time.Time         `json:"created_at"`
}

// Segment selects subscribed contacts by tag. Match "any" (default) needs
// one of Tags, "all" needs every tag. No tags selects every contact.
type Segment struct {
	ID    string   `json:"id"`
	Name  string   `json:"name"`
	Tags  []string `json:"tags"`
	Match string   `json:"match"`
}

// Template is an email with {{var}} placeholders.
type Template struct {
	ID      string `json:"id"`
	Name    string `json:"name"`
	Subject string `json:"subject"`
	Text    string `json:"text"`
	HTML    string `json:"html"`
}

// Campaign sends a template to a segment.
type Campaign struct {
	ID         string     `json:"id"`
	Name       string     `json:"name"`
	TemplateID string     `json:"template_id"`
	SegmentID  string     `json:"segment_id,omitempty"`
	From       string     `json:"from,omitempty"`
	Status     string     `json:"status"` // draft, sending, sent
	Total      int        `json:"total"`
	Sent       int        `json:"sent"`
	Failed     int        `json:"failed"`
	Skipped    int        `json:"skipped"`
	CreatedAt  time.Time  `json:"created_at"`
	StartedAt  *time.Time `json:"started_at,omitempty"`
	FinishedAt *time.Time `json:"finished_at,omitempty"`
}

// LogEntry records one delivery attempt.
type LogEntry struct {
	CampaignID string    `json:"campaign_id"`
	ContactID  string    `json:"contact_id"`
	Email      string    `json:"email"`
	Status     string    `json:"status"` // sent, failed, skipped
	Error      string    `json:"error,omitempty"`
	At         time.Time `json:"at"`
}

type state struct {
	Contacts    map[string]Contact  `json:"contacts"`
	Segments    map[string]Segment  `json:"segments"`
	Templates   map[string]Template `json:"templates"`
	Campaigns   map[string]Campaign `json:"campaigns"`
	Log         []LogEntry          `json:"log"`
	UnsubSecret string              `json:"unsub_secret"`
}

// Store keeps everything in memory, persisted to send.json. Callers lock mu.
type Store struct {
	mu   sync.Mutex
	path string
	s    state
}

func OpenStore(dir string) (*Store, error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	st := &Store{path: filepath.Join(dir, "send.json")}
	b, err := os.ReadFile(st.path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	if err == nil {
		if err := json.Unmarshal(b, &st.s); err != nil {
			return nil, err
		}
	}
	if st.s.Contacts == nil {
		st.s.Contacts = map[string]Contact{}
	}
	if st.s.Segments == nil {
		st.s.Segments = map[string]Segment{}
	}
	if st.s.Templates == nil {
		st.s.Templates = map[string]Template{}
	}
	if st.s.Campaigns == nil {
		st.s.Campaigns = map[string]Campaign{}
	}
	if st.s.UnsubSecret == "" {
		st.s.UnsubSecret = randHex(32)
	}
	// A campaign interrupted by a restart stays recorded, not stuck.
	for id, c := range st.s.Campaigns {
		if c.Status == "sending" {
			c.Status = "interrupted"
			st.s.Campaigns[id] = c
		}
	}
	return st, st.save()
}

// save writes atomically; caller holds mu.
func (st *Store) save() error {
	b, err := json.Marshal(st.s)
	if err != nil {
		return err
	}
	tmp := st.path + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, st.path)
}

func (st *Store) addLog(e LogEntry) {
	st.s.Log = append(st.s.Log, e)
	if len(st.s.Log) > maxLogEntries {
		st.s.Log = st.s.Log[len(st.s.Log)-maxLogEntries:]
	}
}

// Members returns the subscribed contacts a segment selects (nil segment = all).
func (st *Store) members(seg *Segment) []Contact {
	out := []Contact{}
	for _, c := range st.s.Contacts {
		if !c.Unsubscribed && (seg == nil || seg.matches(c)) {
			out = append(out, c)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Email < out[j].Email })
	return out
}

func (seg Segment) matches(c Contact) bool {
	if len(seg.Tags) == 0 {
		return true
	}
	have := map[string]bool{}
	for _, t := range c.Tags {
		have[strings.ToLower(t)] = true
	}
	hits := 0
	for _, t := range seg.Tags {
		if have[strings.ToLower(t)] {
			hits++
		}
	}
	if seg.Match == "all" {
		return hits == len(seg.Tags)
	}
	return hits > 0
}

func sortedValues[T any](m map[string]T, less func(a, b T) bool) []T {
	out := make([]T, 0, len(m))
	for _, v := range m {
		out = append(out, v)
	}
	sort.Slice(out, func(i, j int) bool { return less(out[i], out[j]) })
	return out
}

func randHex(n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return hex.EncodeToString(b)
}

func newID() string { return randHex(8) }
