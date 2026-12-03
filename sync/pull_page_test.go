package sync

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/ZToolsCenter/ztools-sync-server/models"
	"github.com/ZToolsCenter/ztools-sync-server/repository"
)

func TestPageReplayKeepsWatermarkAndFinalFragment(t *testing.T) {
	db := openRevisionHistoryDB(t)
	seedPullChain(t, db, 130)
	s := NewService(repository.New(db))
	ctx := context.Background()
	take := func(req ClientMessage) *PullPage {
		t.Helper()
		p, err := s.PageChanges(ctx, "owner", req)
		if err != nil {
			t.Fatal(err)
		}
		b, err := json.Marshal(p)
		if err != nil || len(b) > PullPageBytes {
			t.Fatalf("page bytes=%d err=%v", len(b), err)
		}
		return p
	}
	p := take(ClientMessage{})
	if p.Next == nil || len(p.Changes) != 128 || p.Seq != 128 {
		t.Fatalf("first page: seq=%d changes=%d", p.Seq, len(p.Changes))
	}
	add := func(rev, parent, body string) {
		t.Helper()
		if err := db.Create(&models.DocumentRevision{UID: "owner", DocID: "doc", Rev: rev, ParentRev: parent, DocJSON: body}).Error; err != nil {
			t.Fatal(err)
		}
		if err := db.Create(&models.Changelog{UID: "owner", DocID: "doc", Rev: rev, ProtocolVersion: 2}).Error; err != nil {
			t.Fatal(err)
		}
	}
	body := `{"value":"` + strings.Repeat("x", 3<<20) + `"}`
	add("131-big", "130-fixture", body)
	end := take(ClientMessage{Cursor: p.Next})
	if end.Seq != 130 || len(end.Changes) != 2 || end.Next != nil {
		t.Fatal("concurrent write overtook watermark")
	}
	p = take(ClientMessage{Since: 130})
	if p.Fragment == nil || p.Next == nil || p.Seq != 130 {
		t.Fatal("oversize entry was prematurely acknowledged")
	}
	var full []byte
	for p.Fragment != nil {
		full = append(full, p.Fragment.Data...)
		if p.Next == nil {
			break
		}
		req := ClientMessage{Cursor: p.Next}
		p = take(req)
		replay := take(req)
		if !bytes.Equal(p.Fragment.Data, replay.Fragment.Data) || p.Seq != replay.Seq {
			t.Fatal("page not reproducible on reconnect")
		}
	}
	var change FullChangeEntry
	if err := json.Unmarshal(full, &change); err != nil || change.Rev != "131-big" || string(change.Doc) != body || p.Seq != 131 || !p.Fragment.Final {
		t.Fatal("fragment assembly changed the revision")
	}
}
