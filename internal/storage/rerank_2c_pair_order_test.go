package storage

import (
	"reflect"
	"testing"
)

// rerank2CEvalPairOrderMethod identifies the formal logical-task ordering rule:
// the task's query index and per-query occurrence ordinal are fixed by its
// logical task number (round*pairs+p), and successive occurrences of the same
// query alternate which arm runs first. No worker id, completion order or
// wall-clock state participates.
const rerank2CEvalPairOrderMethod = "per_query_occurrence_parity_v1"

type rerank2CEvalPairTask struct {
	QueryIndex        int
	Occurrence        int
	FirstBeforeSecond bool
}

func rerank2CEvalPairTaskAt(taskIndex, queryCount int) rerank2CEvalPairTask {
	if queryCount <= 0 {
		panic("rerank2CEvalPairTaskAt: queryCount must be positive")
	}
	if taskIndex < 0 {
		panic("rerank2CEvalPairTaskAt: taskIndex must be non-negative")
	}
	queryIndex := taskIndex % queryCount
	occurrence := taskIndex / queryCount
	return rerank2CEvalPairTask{
		QueryIndex:        queryIndex,
		Occurrence:        occurrence,
		FirstBeforeSecond: occurrence%2 == 0,
	}
}

func rerank2CEvalPairOrderCounts(startTask, taskCount, queryCount int) (firstCounts, secondCounts []int) {
	firstCounts = make([]int, max(queryCount, 0))
	secondCounts = make([]int, max(queryCount, 0))
	if queryCount <= 0 || taskCount <= 0 {
		return firstCounts, secondCounts
	}
	for i := 0; i < taskCount; i++ {
		task := rerank2CEvalPairTaskAt(startTask+i, queryCount)
		if task.FirstBeforeSecond {
			firstCounts[task.QueryIndex]++
		} else {
			secondCounts[task.QueryIndex]++
		}
	}
	return firstCounts, secondCounts
}

// TestRerank2CPairOrderSchedule is pure-memory (no database opened). It checks
// default per-query balance, arbitrary non-multiple sample counts (difference
// at most one per query), determinism, and independence from worker assignment.
func TestRerank2CPairOrderSchedule(t *testing.T) {
	if rerank2CEvalPairOrderMethod != "per_query_occurrence_parity_v1" {
		t.Fatalf("unexpected method=%q", rerank2CEvalPairOrderMethod)
	}
	const (
		queries = 10
		pairs   = 1000
		rounds  = 3
	)
	totalFirst := make([]int, queries)
	totalSecond := make([]int, queries)
	for round := 0; round < rounds; round++ {
		first, second := rerank2CEvalPairOrderCounts(round*pairs, pairs, queries)
		for q := 0; q < queries; q++ {
			if first[q] != 50 || second[q] != 50 {
				t.Fatalf("default round=%d query=%d first=%d second=%d want 50/50", round+1, q, first[q], second[q])
			}
			totalFirst[q] += first[q]
			totalSecond[q] += second[q]
		}
	}
	for q := 0; q < queries; q++ {
		if totalFirst[q] != 150 || totalSecond[q] != 150 {
			t.Fatalf("default total query=%d first=%d second=%d want 150/150", q, totalFirst[q], totalSecond[q])
		}
	}

	// Any sample count not a multiple of the query count (including odd counts)
	// must alternate each query's occurrences with imbalance <=1.
	maxImbalance := 0
	for _, queryCount := range []int{1, 3, 7, 10} {
		for taskCount := 1; taskCount <= 257; taskCount++ {
			for start := 0; start < queryCount; start++ {
				first, second := rerank2CEvalPairOrderCounts(start, taskCount, queryCount)
				againFirst, againSecond := rerank2CEvalPairOrderCounts(start, taskCount, queryCount)
				if !reflect.DeepEqual(first, againFirst) || !reflect.DeepEqual(second, againSecond) {
					t.Fatalf("non-deterministic schedule queryCount=%d start=%d taskCount=%d", queryCount, start, taskCount)
				}
				occurrences := make([]int, queryCount)
				for p := 0; p < taskCount; p++ {
					task := rerank2CEvalPairTaskAt(start+p, queryCount)
					occurrences[task.QueryIndex]++
					if task.Occurrence != (start+p)/queryCount {
						t.Fatalf("occurrence mismatch task=%d queryCount=%d", start+p, queryCount)
					}
				}
				for q := 0; q < queryCount; q++ {
					if first[q]+second[q] != occurrences[q] {
						t.Fatalf("count sum queryCount=%d start=%d taskCount=%d query=%d got=%d want=%d", queryCount, start, taskCount, q, first[q]+second[q], occurrences[q])
					}
					diff := first[q] - second[q]
					if diff < 0 {
						diff = -diff
					}
					if diff > 1 {
						t.Fatalf("imbalance queryCount=%d start=%d taskCount=%d query=%d first=%d second=%d", queryCount, start, taskCount, q, first[q], second[q])
					}
					if diff > maxImbalance {
						maxImbalance = diff
					}
				}
			}
		}
	}

	// Logical sample selection and ordering must not depend on which worker
	// executes a task or when it completes: simulate worker strides 1/4/16 and
	// compare against the direct task-number schedule.
	for _, sampleCount := range []int{1, 7, 99, 100, 101, 999, 1000, 1001} {
		directFirst, directSecond := rerank2CEvalPairOrderCounts(0, sampleCount, queries)
		for _, concurrency := range []int{1, 4, 16} {
			workerFirst := make([]int, queries)
			workerSecond := make([]int, queries)
			for worker := 0; worker < concurrency; worker++ {
				for p := worker; p < sampleCount; p += concurrency {
					task := rerank2CEvalPairTaskAt(p, queries)
					if task.FirstBeforeSecond {
						workerFirst[task.QueryIndex]++
					} else {
						workerSecond[task.QueryIndex]++
					}
					if task.QueryIndex != p%queries {
						t.Fatalf("task=%d query=%d want=%d", p, task.QueryIndex, p%queries)
					}
				}
			}
			if !reflect.DeepEqual(directFirst, workerFirst) || !reflect.DeepEqual(directSecond, workerSecond) {
				t.Fatalf("worker-dependent schedule sampleCount=%d concurrency=%d direct=%v/%v worker=%v/%v", sampleCount, concurrency, directFirst, directSecond, workerFirst, workerSecond)
			}
		}
	}

	t.Logf("RERANK_PAIR_ORDER_TEST method=%s default_round_first=50 default_round_second=50 default_total_first=150 default_total_second=150 non_multiple_max_diff=%d deterministic=true task_number_only=true",
		rerank2CEvalPairOrderMethod, maxImbalance)
}
