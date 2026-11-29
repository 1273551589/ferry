package store

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/sleep/ferry/internal/proto"
)

func openHist(t *testing.T) *History {
	t.Helper()
	s, err := Open(filepath.Join(t.TempDir(), "h.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return NewHistory(s)
}

func TestHistoryWriteAndRead(t *testing.T) {
	h := openHist(t)
	base := time.Unix(1796000000, 0)
	h.Now = func() time.Time { return base }
	var peer proto.DeviceID
	copy(peer[:], "peer1234")
	err := h.Write(Record{
		PeerID: peer, Role: "send", ChunkSize: 1 << 20, State: "done", Bytes: 4096,
		Files: []FileRecord{{ID: 1, RelPath: "a.txt", Size: 4096, State: "done"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	list, err := h.Recent(10)
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 1 {
		t.Fatalf("%d entries", len(list))
	}
	e := list[0]
	if e.Role != "send" || e.State != "done" || e.Bytes != 4096 || e.FileCount != 1 {
		t.Fatalf("%+v", e)
	}
	t.Logf("sid=%s role=%s bytes=%d files=%d", e.SessionID, e.Role, e.Bytes, e.FileCount)
}

func TestHistoryRecentOrderAndLimit(t *testing.T) {
	h := openHist(t)
	base := time.Unix(1796000000, 0)
	for i := 0; i < 5; i++ {
		h.Now = func() time.Time { return base.Add(time.Duration(i) * time.Minute) }
		if err := h.Write(Record{Role: "recv", State: "done", Bytes: int64(i + 1)}); err != nil {
			t.Fatal(err)
		}
	}
	list, _ := h.Recent(3)
	if len(list) != 3 {
		t.Fatalf("%d", len(list))
	}
	if list[0].Bytes != 5 {
		t.Fatalf("newest is %d", list[0].Bytes)
	}
}

func TestHistoryPrune(t *testing.T) {
	h := openHist(t)
	base := time.Unix(1796000000, 0)
	h.Now = func() time.Time { return base.Add(-48 * time.Hour) }
	h.Write(Record{Role: "send", State: "done"})
	h.Now = func() time.Time { return base }
	h.Write(Record{Role: "send", State: "done"})
	n, err := h.Prune(24 * time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Fatalf("pruned %d", n)
	}
	list, _ := h.Recent(10)
	if len(list) != 1 {
		t.Fatalf("remaining %d", len(list))
	}
}

func TestHistoryRejectsBadValues(t *testing.T) {
	h := openHist(t)
	if err := h.Write(Record{Role: "bogus", State: "done"}); err == nil {
		t.Fatal("accepted a bad role")
	}
	if err := h.Write(Record{Role: "send", State: "bogus"}); err == nil {
		t.Fatal("accepted a bad state")
	}
}

func TestHistoryNilIsNoOp(t *testing.T) {
	var h *History
	if err := h.Write(Record{Role: "send", State: "done"}); err != nil {
		t.Fatal(err)
	}
	if list, err := h.Recent(5); err != nil || list != nil {
		t.Fatal(err)
	}
	if n, err := h.Prune(time.Hour); err != nil || n != 0 {
		t.Fatal(err)
	}
}
