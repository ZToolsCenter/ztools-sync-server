package sync

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"

	"github.com/ZToolsCenter/ztools-sync-server/repository"
)

const PullPageBytes = 2 << 20

// Includes the longest escaped document/revision IDs, cursor, and envelope.
const pagePayloadBytes = PullPageBytes - 16*1024
const fragmentBytes = pagePayloadBytes / 4 * 3

// A cursor describes applied keys, never a database transaction or an open socket.
type PullCursor struct {
	Through  int64  `json:"through"`
	Epoch    int64  `json:"epoch"`
	Snapshot bool   `json:"snapshot,omitempty"`
	After    int64  `json:"after"`
	Doc      string `json:"doc,omitempty"`
	Rev      string `json:"rev,omitempty"`
	Digest   string `json:"digest,omitempty"`
	Offset   int    `json:"offset,omitempty"`
}

type PullFragment struct {
	Digest string `json:"digest"`
	Offset int    `json:"offset"`
	Data   []byte `json:"data"`
	Final  bool   `json:"final"`
}

type PullPage struct {
	Type     string            `json:"type"`
	Changes  []json.RawMessage `json:"changes,omitempty"`
	Fragment *PullFragment     `json:"fragment,omitempty"`
	Next     *PullCursor       `json:"next,omitempty"`
	Seq      int64             `json:"seq"`
	Snapshot bool              `json:"snapshot"`
	Epoch    int64             `json:"epoch"`
}

type pageEntry struct {
	doc, rev, winner string
	seq              int64
	resolution       *Resolution
}

func pageEntries(ctx context.Context, repo *repository.Repository, uid string, c PullCursor) ([]pageEntry, error) {
	var entries []pageEntry
	if !c.Snapshot {
		logs, err := repo.ChangelogPage(uid, c.After, c.Through, pullPageSize+1)
		for _, log := range logs {
			entries = append(entries, pageEntry{log.DocID, log.Rev, log.WinnerRev, log.Seq, parseResolution(log.Resolution)})
		}
		return entries, err
	}
	rows, err := repo.LeafRevisionHeadersPage(uid, c.Doc, c.Rev, c.Doc == "", pullPageSize+1)
	lastDoc, winner := "", ""
	for i, row := range rows {
		if i == 0 || lastDoc != row.DocID {
			lastDoc = row.DocID
			winner, err = snapshotWinnerRev(ctx, repo, uid, lastDoc)
			if err != nil {
				return nil, err
			}
		}
		entries = append(entries, pageEntry{row.DocID, row.Rev, winner, 0, nil})
	}
	return entries, err
}

// PageChanges returns one independently acknowledged page. A fragment hashes
// the entire entry so concurrent ancestry repairs cannot splice two versions.
func (s *Service) PageChanges(ctx context.Context, uid string, req ClientMessage) (*PullPage, error) {
	ctx, cancel := context.WithTimeout(ctx, MaxPullDuration)
	defer cancel()
	release, err := s.pulls.acquire(ctx, uid)
	if err != nil {
		return nil, err
	}
	defer release()
	repo := s.repo.WithContext(ctx)
	epoch, err := s.SyncEpochContext(ctx)
	if err != nil {
		return nil, err
	}
	c := PullCursor{}
	if req.Cursor != nil && req.Cursor.Epoch == epoch {
		c = *req.Cursor
		if c.After < 0 || c.Through < c.After || c.Offset < 0 || len(c.Doc) > 1020 || len(c.Rev) > 764 || len(c.Digest) > 64 {
			return nil, errors.New("invalid pull cursor")
		}
	} else {
		through, err := repo.MaxSeq(uid)
		if err != nil {
			return nil, err
		}
		c = PullCursor{Through: through, After: req.Since, Epoch: epoch, Snapshot: req.Snapshot || req.Cursor != nil || req.Since > through}
		if c.Snapshot {
			c.After = 0
		}
	}
	page := &PullPage{Type: "pull_page", Seq: c.After, Epoch: epoch, Snapshot: c.Snapshot}
	entries, err := pageEntries(ctx, repo, uid, c)
	if err != nil {
		return nil, err
	}
	reader := newRevisionHistoryReader(repo, uid)
	reader.compact = true
	reader.anchorDoc, reader.anchorRev = c.Doc, c.Rev
	used := 0
	for i, entry := range entries {
		if i == pullPageSize {
			page.Next = &c
			return page, nil
		}
		var encoded []byte
		err := emitRevision(ctx, repo, reader, uid, entry.doc, entry.rev, entry.seq, entry.winner, entry.resolution, func(change FullChangeEntry) error {
			var err error
			encoded, err = json.Marshal(change)
			return err
		})
		if err != nil && !errors.Is(err, errMissingPullRevision) {
			return nil, err
		}
		if len(encoded) > 0 && len(page.Changes) > 0 && used+len(encoded)+1 > pagePayloadBytes {
			page.Next = &c
			return page, nil
		}
		if len(encoded) > pagePayloadBytes {
			sum := sha256.Sum256(encoded)
			digest := hex.EncodeToString(sum[:])
			offset := c.Offset
			if c.Digest != digest || offset >= len(encoded) {
				offset = 0
			}
			end := min(offset+fragmentBytes, len(encoded))
			page.Fragment = &PullFragment{digest, offset, encoded[offset:end], end == len(encoded)}
			if !page.Fragment.Final {
				c.Digest, c.Offset = digest, end
				page.Next = &c
				return page, nil
			}
		} else if len(encoded) > 0 {
			page.Changes = append(page.Changes, encoded)
			used += len(encoded) + 1
		}
		c.Doc, c.Rev, c.After = entry.doc, entry.rev, entry.seq
		if len(encoded) == 0 {
			// A skipped log entry cannot act as an acknowledged ancestor.
			if !c.Snapshot {
				c.Doc, c.Rev = "", ""
			}
		}
		reader.anchorDoc, reader.anchorRev = c.Doc, c.Rev
		c.Digest, c.Offset = "", 0
		page.Seq = c.After
		if page.Fragment != nil && i+1 < len(entries) {
			page.Next = &c
			return page, nil
		}
	}
	page.Seq = c.Through
	return page, nil
}
