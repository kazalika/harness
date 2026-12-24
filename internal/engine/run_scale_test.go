package engine

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"harness/internal/config"
	"harness/internal/store"
)

func TestBatchBounds(t *testing.T) {
	box := make([]queuedMessage, 20)
	for i := range box {
		box[i].MessageID = fmt.Sprint(i)
	}
	batch, rest := claimBatch(box)
	if len(batch) != 16 || len(rest) != 4 || rest[0].MessageID != "16" || cap(batch) != 16 {
		t.Fatal("bad message boundary")
	}
	box[0].Summary = strings.Repeat("я", 47999)
	box[1].Summary = "я"
	box[2].Summary = "я"
	batch, rest = claimBatch(box)
	if len(batch) != 2 || rest[0].MessageID != "2" {
		t.Fatal("bad rune boundary")
	}
	box[0].Summary += "яя"
	batch, rest = claimBatch(box)
	if len(batch) != 1 || rest[0].MessageID != "1" {
		t.Fatal("oversized message starvation")
	}
}

func TestProcessReservation25(t *testing.T) {
	rt, mock := testRuntime(t, 25, config.TeamBudgets{MaxActiveProcesses: 3})
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	var wg sync.WaitGroup
	start := make(chan struct{})
	for _, ag := range rt.agents {
		ag.inTurn = true
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			if _, _, err := rt.prepareAgentSession(ctx, ag); err != nil {
				t.Error(err)
			}
			rt.mu.Lock()
			ag.inTurn = false
			rt.signalProcessesLocked()
			rt.mu.Unlock()
		}()
	}
	close(start)
	wg.Wait()
	if peak := mock.PeakActiveSessions(); peak > 3 || len(mock.StartRecords()) != 25 || rt.startingProcs != 0 || rt.closingProcs != 0 {
		t.Fatalf("peak %d starts %d reserved %d closing %d", peak, len(mock.StartRecords()), rt.startingProcs, rt.closingProcs)
	}
}

func TestReservationReleasesTurnWhileWaiting(t *testing.T) {
	rt, _ := testRuntime(t, 2, config.TeamBudgets{MaxActiveProcesses: 1})
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	lead := rt.agents["lead"]
	lead.inTurn = true
	if _, _, err := rt.prepareAgentSession(ctx, lead); err != nil {
		t.Fatal(err)
	}
	sem := make(chan struct{}, 1)
	waiter := newTurnSlot(sem, nil, nil, false)
	if err := waiter.acquire(ctx); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- rt.reserveProcess(ctx, "worker1", waiter) }()
	// A permission continuation on the only live process must be able to run.
	continuation := newTurnSlot(sem, nil, nil, false)
	if err := continuation.acquire(ctx); err != nil {
		t.Fatal(err)
	}
	cancel()
	if err := <-done; err == nil {
		t.Fatal("cancelled reservation succeeded")
	}
	continuation.release()
	if rt.startingProcs != 0 {
		t.Fatal("leaked reservation")
	}
}

func TestGitHeadThrottle(t *testing.T) {
	rt, _ := testRuntime(t, 2, config.TeamBudgets{})
	dir := t.TempDir()
	rt.recordDynamicWorktree(dir)
	stamp := rt.gitHeadCheckedAt[dir]
	rt.checkGitCommitProgress()
	if stamp.IsZero() || rt.gitHeadCheckedAt[dir] != stamp {
		t.Fatal("duplicate git probe")
	}
	rt.gitHeadCheckedAt[dir] = stamp.Add(-3 * time.Second)
	rt.checkGitCommitProgress()
	if rt.gitHeadCheckedAt[dir].Before(stamp) {
		t.Fatal("probe did not refresh")
	}
}

func openFDs() int {
	entries, err := os.ReadDir("/proc/self/fd")
	if err != nil {
		return -1
	}
	return len(entries)
}

// Simulate a daemon crash with 25 durable queues. A delivery and a new
// high-priority message after the last checkpoint exercise both replay paths.
func scaleFixture(t testing.TB, rotate int64) (*store.Store, string, int64) {
	t.Helper()
	st, err := store.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	st.SetJournalRotateBytes(rotate)
	agents := map[string]store.AgentStateSnapshot{}
	for i := 0; i < 25; i++ {
		agents[fmt.Sprint(i)] = store.AgentStateSnapshot{}
	}
	r, err := st.CreateRun(store.RunRecord{Agents: agents, Metrics: store.RunMetrics{TotalTurns: 25}})
	if err != nil {
		t.Fatal(err)
	}
	var seq int64
	add := func(kind, agent string, p any) {
		e, err := st.AppendRunEvent(r.ID, kind, agent, p)
		seq++
		if err != nil || e.Seq != seq {
			t.Fatalf("seq %d: %v", seq, err)
		}
	}
	for id := range agents {
		add("message_queued", "lead", queuedMessage{To: id, MessageID: "old" + id})
	}
	for i := 0; i < 20000; i++ {
		add("text_delta", fmt.Sprint(i%25), json.RawMessage(`{"text":"offline"}`))
	}
	st.SetJournalRotateBytes(-1)
	add("message_delivered", "0", map[string][]string{"message_ids": {"old0"}})
	add("message_queued", "lead", queuedMessage{To: "1", MessageID: "new", Priority: "high"})
	// Critical appends are durable. Leave a torn, uncommitted record at EOF.
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	file, err := os.OpenFile(filepath.Join(st.RunDir(r.ID), "events.jsonl"), os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = file.WriteString(`{"seq":`); err != nil {
		t.Fatal(err)
	}
	if err = file.Close(); err != nil {
		t.Fatal(err)
	}
	st, err = store.New(st.StateDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := st.Close(); err != nil {
			t.Error(err)
		}
	})
	eng := &Engine{store: st}
	recovered, err := eng.ReconcileInterruptedRuns(context.Background())
	if err != nil || len(recovered) != 1 || recovered[0].Status != store.RunStatusPausedInterrupted {
		t.Fatalf("recovery %d: %v", len(recovered), err)
	}
	boxes, err := ReconstructUndeliveredMessages(st, r.ID)
	if err != nil || countMessages(boxes) != 25 || len(boxes["0"]) != 0 || len(boxes["1"]) != 2 || boxes["1"][0].MessageID != "new" || boxes["1"][1].MessageID != "old1" {
		t.Fatalf("recovered %v: %v", boxes, err)
	}
	return st, r.ID, seq + 1
}

func TestScale25Agents20K(t *testing.T) {
	g, f := runtime.NumGoroutine(), openFDs()
	st, id, last := scaleFixture(t, 16<<10)
	files, err := os.ReadDir(filepath.Join(st.RunDir(id), "events-archive"))
	if err != nil || len(files) < 2 {
		t.Fatalf("segments %d: %v", len(files), err)
	}
	for cursor := last + 1; cursor > 1; {
		rec, p, err := st.RunPageSnapshot(id, cursor, 300)
		if err != nil || rec.Metrics.TotalTurns != 25 || p.TotalEvents != last || p.LastSeq != last || len(p.Events) != min(int(cursor-1), 300) || p.NewestSeq != cursor-1 || p.HasMore != (p.OldestSeq > 1) {
			t.Fatalf("page before %d length %d: %v", cursor, len(p.Events), err)
		}
		for i, e := range p.Events {
			if e.Seq != p.OldestSeq+int64(i) {
				t.Fatalf("gap at %d", e.Seq)
			}
		}
		cursor = p.OldestSeq
	}
	if err = st.Close(); err != nil {
		t.Fatal(err)
	}
	g2, f2 := runtime.NumGoroutine(), openFDs()
	t.Logf("%d events, %d segments, goroutines %d -> %d, FDs %d -> %d", last, len(files), g, g2, f, f2)
	if g2 > g+4 || f >= 0 && f2 > f+4 {
		t.Fatal("resource leak")
	}
}

func BenchmarkScale25Agents20K(b *testing.B) {
	st, id, last := scaleFixture(b, 256<<10)
	for _, limit := range []int{0, 500} {
		b.Run(fmt.Sprintf("Tail%d", limit), func(b *testing.B) {
			want := int(last)
			if limit > 0 {
				want = limit
			}
			b.ReportAllocs()
			for i := 0; i < b.N; i++ {
				_, page, err := st.RunPageSnapshot(id, 0, limit)
				if err != nil || page.LastSeq != last || len(page.Events) != want {
					b.Fatal("bad page", err)
				}
			}
		})
	}
}
