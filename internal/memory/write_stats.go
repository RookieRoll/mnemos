package memory

import (
	"errors"
	"sync"
	"time"
)

// ErrCommitOutcomeUnknown marks an error returned by the store's transaction
// commit step: the write may or may not have committed. Callers must reconcile
// by replaying the same event key instead of blindly treating it as rejected.
var ErrCommitOutcomeUnknown = errors.New("memory: transaction commit outcome unknown")

// WriteStats is the low-cardinality, sanitized server-side write reliability
// summary. It deliberately has no dimensions for content, event keys, action
// context, chats, credentials, projects, agents, or sessions.
type WriteStats struct {
	Requests        int64            `json:"requests"`
	LatencyMicros   int64            `json:"latency_micros"`
	LatencyBuckets  map[string]int64 `json:"latency_buckets"`
	New             int64            `json:"new"`
	Deduped         int64            `json:"deduped"`
	Replayed        int64            `json:"replayed"`
	Rejected        int64            `json:"rejected"`
	Conflict        int64            `json:"conflict"`
	CommitUnknown   int64            `json:"commit_unknown"`
	CommitSucceeded int64            `json:"commit_succeeded"`
	// Response handling is split into serialization, transport send outcome,
	// and trusted host confirmation. Unknown send/host outcomes never count as
	// success. ResponseOK/ResponseFailed remain compatibility aliases (send OK;
	// serialization or send failure) and are never incremented by unknown.
	ResponseSerialized      int64 `json:"response_serialized"`
	ResponseSerializeFailed int64 `json:"response_serialize_failed"`
	ResponseSendOK          int64 `json:"response_send_ok"`
	ResponseSendFailed      int64 `json:"response_send_failed"`
	ResponseSendUnknown     int64 `json:"response_send_unknown"`
	ResponseHostConfirmed   int64 `json:"response_host_confirmed"`
	ResponseHostUnknown     int64 `json:"response_host_unknown"`
	ResponseOK              int64 `json:"response_ok"`
	ResponseFailed          int64 `json:"response_failed"`
	// Global publication application counters (requests/submitted/new,
	// rejected, replayed, unknown commit outcome). They carry no content,
	// project, agent, session, or reason dimensions.
	PublicationRequests  int64 `json:"publication_requests"`
	PublicationSubmitted int64 `json:"publication_submitted"`
	PublicationRejected  int64 `json:"publication_rejected"`
	PublicationReplayed  int64 `json:"publication_replayed"`
	PublicationUnknown   int64 `json:"publication_unknown"`
}

const (
	WriteSendOK      = "ok"
	WriteSendFailed  = "failed"
	WriteSendUnknown = "unknown"
)

var writeLatencyBucketNames = []string{"le_10ms", "le_50ms", "le_250ms", "le_1s", "gt_1s"}

type writeStatsRecorder struct {
	mu sync.Mutex
	st WriteStats
}

func newWriteStatsRecorder() *writeStatsRecorder {
	st := WriteStats{LatencyBuckets: make(map[string]int64, len(writeLatencyBucketNames))}
	for _, name := range writeLatencyBucketNames {
		st.LatencyBuckets[name] = 0
	}
	return &writeStatsRecorder{st: st}
}

func writeLatencyBucket(d time.Duration) string {
	switch {
	case d <= 10*time.Millisecond:
		return "le_10ms"
	case d <= 50*time.Millisecond:
		return "le_50ms"
	case d <= 250*time.Millisecond:
		return "le_250ms"
	case d <= time.Second:
		return "le_1s"
	default:
		return "gt_1s"
	}
}

func (r *writeStatsRecorder) addRequest(d time.Duration) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.st.Requests++
	r.st.LatencyMicros += d.Microseconds()
	r.st.LatencyBuckets[writeLatencyBucket(d)]++
}

func (r *writeStatsRecorder) observe(d time.Duration, res *SaveResult, err error) {
	r.addRequest(d)
	r.mu.Lock()
	defer r.mu.Unlock()
	switch {
	case err == nil && res != nil:
		switch {
		case res.Replayed:
			r.st.Replayed++
		case res.Deduped:
			r.st.Deduped++
		default:
			r.st.New++
		}
		r.st.CommitSucceeded++
	case err != nil && errors.Is(err, ErrCommitOutcomeUnknown):
		r.st.CommitUnknown++
	case err != nil && errors.Is(err, ErrConflict):
		r.st.Conflict++
	default:
		r.st.Rejected++
	}
}

func (r *writeStatsRecorder) reject(d time.Duration, err error) {
	r.addRequest(d)
	r.mu.Lock()
	defer r.mu.Unlock()
	if err != nil && errors.Is(err, ErrConflict) {
		r.st.Conflict++
		return
	}
	r.st.Rejected++
}

func (r *writeStatsRecorder) serialization(ok bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if ok {
		r.st.ResponseSerialized++
	} else {
		r.st.ResponseSerializeFailed++
		r.st.ResponseFailed++
	}
}

func (r *writeStatsRecorder) send(outcome string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	switch outcome {
	case WriteSendOK:
		r.st.ResponseSendOK++
		r.st.ResponseOK++
	case WriteSendFailed:
		r.st.ResponseSendFailed++
		r.st.ResponseFailed++
	default:
		// Unknown or unrecognized outcomes never report success.
		r.st.ResponseSendUnknown++
	}
}

func (r *writeStatsRecorder) hostConfirmation(confirmed bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if confirmed {
		r.st.ResponseHostConfirmed++
		return
	}
	r.st.ResponseHostUnknown++
}

func (r *writeStatsRecorder) publicationRequest() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.st.PublicationRequests++
}

func (r *writeStatsRecorder) publicationRejected() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.st.PublicationRequests++
	r.st.PublicationRejected++
}

func (r *writeStatsRecorder) publicationOutcome(replayed bool, err error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	switch {
	case err == nil && replayed:
		r.st.PublicationReplayed++
	case err == nil:
		r.st.PublicationSubmitted++
	case errors.Is(err, ErrCommitOutcomeUnknown):
		r.st.PublicationUnknown++
	default:
		r.st.PublicationRejected++
	}
}

func (r *writeStatsRecorder) snapshot() WriteStats {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := r.st
	out.LatencyBuckets = make(map[string]int64, len(r.st.LatencyBuckets))
	for k, v := range r.st.LatencyBuckets {
		out.LatencyBuckets[k] = v
	}
	return out
}
