package transport

import (
	"context"
	"sync"
)

// SeqStep is one command of a "seq" operation. The worker continues with the next step after a
// code in OK (or after any code, with Any), completes the operation after a code in End, and
// stops the batch after any other result. A "stat" step has code 0 (exists) or 3 (missing).
type SeqStep struct {
	Op        string `json:"op"` // "exec" or "stat"
	Script    string `json:"script,omitempty"`
	Path      string `json:"path,omitempty"`
	Sudo      bool   `json:"sudo,omitempty"`
	TimeoutMS int64  `json:"timeout_ms,omitempty"`
	OK        []int  `json:"ok,omitempty"`
	End       []int  `json:"end,omitempty"`
	Any       bool   `json:"any,omitempty"`
}

func (st SeqStep) key() string {
	if st.Op == "stat" {
		return SpecKeyStat(st.Sudo, st.Path)
	}
	return SpecKeyExec(st.Sudo, st.Script)
}

// TaskBatcher is a PrimBatcher that also runs the commands of tasks ("seq") and compares the
// state of satisfied tasks ("same") in a batch.
type TaskBatcher interface {
	PrimBatcher
	// ReloadsShellEnv reports whether later operations of a batch see the shell startup files
	// that earlier operations changed.
	ReloadsShellEnv() bool
	// Replay answers the next commands from the results of a "seq" operation, so that the normal
	// code of the task reads them. A command without a result runs on the machine.
	Replay(steps []SeqStep, results []WireResp)
	// EndReplay ends Replay and returns the number of results that no command read.
	EndReplay() int
}

type replayQueue struct {
	keys    []string
	results []WireResp
}

// Replay implements TaskBatcher.
func (s *SSH) Replay(steps []SeqStep, results []WireResp) {
	q := &replayQueue{results: append([]WireResp(nil), results...)}
	for i := range results {
		q.keys = append(q.keys, steps[i].key())
	}
	s.wireMu.Lock()
	s.replay = q
	s.wireMu.Unlock()
}

// EndReplay implements TaskBatcher.
func (s *SSH) EndReplay() int {
	s.wireMu.Lock()
	defer s.wireMu.Unlock()
	q := s.replay
	s.replay = nil
	if q == nil {
		return 0
	}
	return len(q.keys)
}

// takeReplay returns the first unread result of key. The caller holds wireMu.
func (s *SSH) takeReplay(key string) (WireResp, bool) {
	if s.replay == nil {
		return WireResp{}, false
	}
	for i, k := range s.replay.keys {
		if k == key {
			resp := s.replay.results[i]
			s.replay.keys = append(s.replay.keys[:i], s.replay.keys[i+1:]...)
			s.replay.results = append(s.replay.results[:i], s.replay.results[i+1:]...)
			return resp, true
		}
	}
	return WireResp{}, false
}

// ReadRecorder collects what a check reads on the machine, with the tag of each result. The same
// tags later mean that the check has the same result.
type ReadRecorder struct {
	mu     sync.Mutex
	reads  []SpecReq
	opaque bool
}

type recorderKey struct{}

// WithReadRecorder returns a context whose reads go to rec.
func WithReadRecorder(ctx context.Context, rec *ReadRecorder) context.Context {
	return context.WithValue(ctx, recorderKey{}, rec)
}

// Reads returns the recorded reads. ok is false when a read has no tag, so that its state cannot
// be compared.
func (r *ReadRecorder) Reads() (reads []SpecReq, ok bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]SpecReq(nil), r.reads...), !r.opaque
}

// CopyTo adds the reads of r to the recorder of ctx, for a result that several checks share.
func (r *ReadRecorder) CopyTo(ctx context.Context) {
	reads, ok := r.Reads()
	for _, q := range reads {
		recordRead(ctx, q, q.Tag)
	}
	if !ok {
		recordRead(ctx, SpecReq{}, "")
	}
}

func recordRead(ctx context.Context, q SpecReq, tag string) {
	rec, _ := ctx.Value(recorderKey{}).(*ReadRecorder)
	if rec == nil {
		return
	}
	rec.mu.Lock()
	defer rec.mu.Unlock()
	if tag == "" {
		rec.opaque = true
		return
	}
	q.Tag = tag
	rec.reads = append(rec.reads, q)
}
