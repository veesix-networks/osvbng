// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package latest

import (
	"fmt"
	"slices"
	"sync"
	"testing"
	"time"
)

func drain(q *Queue[int]) []int {
	var out []int
	for {
		v, ok := q.Take()
		if !ok {
			return out
		}
		out = append(out, v)
	}
}

func TestOneMessageASubjectInTheOrderTheyStartedToWait(t *testing.T) {
	q := New[int]()
	q.Put("a", 1)
	q.Put("b", 2)
	q.Put("a", 3)
	if got := drain(q); !slices.Equal(got, []int{3, 2}) {
		t.Fatalf("took %v", got)
	}
	// Taken, a subject waits anew at the back.
	q.Put("b", 4)
	q.Put("a", 5)
	if v, ok := q.Take(); !ok || v != 4 {
		t.Fatalf("took %d %v", v, ok)
	}
	q.Put("b", 6)
	if got := drain(q); !slices.Equal(got, []int{5, 6}) {
		t.Fatalf("took %v", got)
	}
	q.Put("a", 7)
	q.Clear()
	if v, ok := q.Take(); ok {
		t.Fatalf("a cleared queue gave %d", v)
	}
}

// Every subject's last message reaches a reader that answers each Ready
// with one Take, with writers racing it.
func TestAReaderBehindItsWritersEndsOnEverySubjectsLastMessage(t *testing.T) {
	const writers, subjects, rounds = 4, 500, 50
	q := New[int]()
	var wg sync.WaitGroup
	for w := range writers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for r := range rounds {
				for s := w; s < subjects; s += writers {
					q.Put(fmt.Sprint(s), r*subjects+s)
				}
			}
		}()
	}
	last := map[int]int{}
	settled := func() bool {
		for s := range subjects {
			if last[s] != (rounds-1)*subjects+s {
				return false
			}
		}
		return true
	}
	timeout := time.After(10 * time.Second)
	for !settled() {
		select {
		case <-q.Ready():
			if v, ok := q.Take(); ok {
				last[v%subjects] = v
			}
		case <-timeout:
			t.Fatal("a subject's last message never came")
		}
	}
	wg.Wait()
}
