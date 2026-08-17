/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package controller

import (
	"testing"
	"time"
)

func TestParseCron(t *testing.T) {
	loc := time.UTC
	cases := []struct {
		name    string
		expr    string
		wantErr bool
	}{
		{"standard 5-field", "0 9 * * *", false},
		{"with seconds", "*/5 * * * * *", false},
		{"step in seconds field", "1/5 * * * * *", false},
		{"descriptor", "@hourly", false},
		{"empty", "", true},
		{"too many fields", "1 2 3 4 5 6 7", true},
		{"invalid minute", "61 * * * *", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := parseCron(tc.expr, loc)
			if (err != nil) != tc.wantErr {
				t.Fatalf("parseCron(%q) error = %v, wantErr = %v", tc.expr, err, tc.wantErr)
			}
		})
	}
}

func TestParseCronTimezone(t *testing.T) {
	loc, err := time.LoadLocation("Asia/Shanghai")
	if err != nil {
		t.Fatalf("failed to load location: %v", err)
	}
	sched, err := parseCron("0 9 * * *", loc)
	if err != nil {
		t.Fatalf("parseCron failed: %v", err)
	}
	// 09:00 Asia/Shanghai (UTC+8) = 01:00 UTC.
	from := time.Date(2026, 8, 3, 0, 0, 0, 0, time.UTC)
	got := sched.Next(from)
	want := time.Date(2026, 8, 3, 1, 0, 0, 0, time.UTC)
	if !got.Equal(want) {
		t.Fatalf("next occurrence = %v, want %v", got, want)
	}
}

func TestLatestMissedOccurrence(t *testing.T) {
	sched, err := parseCron("*/5 * * * *", time.UTC) // every 5 minutes
	if err != nil {
		t.Fatalf("parseCron failed: %v", err)
	}
	now := time.Date(2026, 8, 3, 10, 12, 0, 0, time.UTC)

	t.Run("latest occurrence after last applied", func(t *testing.T) {
		last := time.Date(2026, 8, 3, 10, 0, 0, 0, time.UTC)
		got, ok := latestMissedOccurrence(sched, &last, now)
		want := time.Date(2026, 8, 3, 10, 10, 0, 0, time.UTC)
		if !ok || !got.Equal(want) {
			t.Fatalf("got %v (ok=%v), want %v", got, ok, want)
		}
	})

	t.Run("catch-up window without last applied", func(t *testing.T) {
		got, ok := latestMissedOccurrence(sched, nil, now)
		want := time.Date(2026, 8, 3, 10, 10, 0, 0, time.UTC)
		if !ok || !got.Equal(want) {
			t.Fatalf("got %v (ok=%v), want %v", got, ok, want)
		}
	})

	t.Run("no duplicate when last applied is the latest occurrence", func(t *testing.T) {
		last := time.Date(2026, 8, 3, 10, 10, 0, 0, time.UTC)
		if _, ok := latestMissedOccurrence(sched, &last, now); ok {
			t.Fatal("expected no missed occurrence")
		}
	})

	t.Run("occurrence exactly at now is missed", func(t *testing.T) {
		now := time.Date(2026, 8, 3, 10, 10, 0, 0, time.UTC)
		last := time.Date(2026, 8, 3, 10, 5, 0, 0, time.UTC)
		got, ok := latestMissedOccurrence(sched, &last, now)
		want := time.Date(2026, 8, 3, 10, 10, 0, 0, time.UTC)
		if !ok || !got.Equal(want) {
			t.Fatalf("got %v (ok=%v), want %v", got, ok, want)
		}
	})

	t.Run("stale occurrences outside the catch-up window are ignored", func(t *testing.T) {
		// last applied days ago: only occurrences inside the 10 minute window count.
		now := time.Date(2026, 8, 3, 10, 12, 0, 0, time.UTC)
		got, ok := latestMissedOccurrence(sched, nil, now)
		if !ok || got.Before(now.Add(-catchUpWindow)) {
			t.Fatalf("got %v (ok=%v), want an occurrence inside the catch-up window", got, ok)
		}
	})
}
