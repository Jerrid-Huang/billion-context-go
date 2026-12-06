// Command bili-import-ts imports the TypeScript session store into the flat
// unit ledger: every block is rebuilt from the stored CoreMessage payloads, each
// seq range is expanded to whole unit boundaries, and identities are recomputed.
package main

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"sort"
	"strings"

	"billioncontext/internal/core"
	"billioncontext/internal/flatledger"
	"billioncontext/internal/storage"
	"billioncontext/internal/unit"
)

type msgRow struct {
	Seq        int64  `json:"seq"`
	MsgID      string `json:"msg_id"`
	Identity   string `json:"identity"`
	ContentHex string `json:"content_hex"`
}

type blockRow struct {
	BlockID    string `json:"block_id"`
	Ord        int    `json:"ord"`
	Start      int64  `json:"start_seq"`
	End        int64  `json:"end_seq"`
	Active     int    `json:"active"`
	PayloadRaw string `json:"payload_json"`
}

type mediaRow struct {
	Seq      int64  `json:"seq"`
	MediaHex string `json:"media_hex"`
}

type tsCore struct {
	core.CoreMessage
	ImageBase64 json.RawMessage `json:"imageBase64"`
}

type mediaRef struct {
	Hash string `json:"$media"`
}

type payload struct {
	Summary        string   `json:"summary"`
	DirectMessages []string `json:"directMessageIds"`
	DirectBlocks   []string `json:"directBlockIds"`
}

type sessionRow struct {
	ID string `json:"session_id"`
}

type stats struct {
	sessions, messages, blocks, active, nested, degraded, skipped int
}

func main() {
	ts := flag.String("ts", "", "TypeScript session database (required)")
	dsn := flag.String("dsn", os.Getenv("BILI_DATABASE_URL"), "PostgreSQL DSN for -write")
	write := flag.Bool("write", false, "insert into PostgreSQL instead of only reporting")
	migrate := flag.Bool("migrate", true, "apply embedded migrations before writing")
	only := flag.String("session", "", "import only this session id")
	flag.Parse()
	if *ts == "" {
		fail("-ts is required")
	}
	if *write && *dsn == "" {
		fail("write requires -dsn or BILI_DATABASE_URL")
	}
	var sessions []sessionRow
	if err := query(*ts, "select distinct session_id from blocks order by session_id", &sessions); err != nil {
		fail(err.Error())
	}
	all := make([]flatledger.Block, 0, 256)
	last := map[flatledger.Hash]string{}
	ids := map[flatledger.Hash]bool{}
	var s stats
	for _, row := range sessions {
		if *only != "" && row.ID != *only {
			continue
		}
		msgs, blocks, media, err := load(*ts, row.ID)
		if err != nil {
			fmt.Fprintf(os.Stderr, "%s: %v\n", row.ID, err)
			s.skipped++
			continue
		}
		imported, affected, nested, err := importSession(msgs, blocks, media)
		if err != nil {
			fmt.Fprintf(os.Stderr, "%s: %v\n", row.ID, err)
			s.skipped++
			continue
		}
		s.sessions++
		s.messages += len(msgs)
		s.blocks += len(imported)
		s.nested += nested
		for i, blk := range imported {
			if affected[i] {
				s.degraded++
				continue
			}
			if blk.Alive {
				s.active++
			}
			if ids[blk.ID()] {
				continue
			}
			if other, ok := last[blk.LastID]; ok {
				fmt.Fprintf(os.Stderr, "duplicate last %x: %s and %s\n", blk.LastID[:6], other, row.ID)
				continue
			}
			ids[blk.ID()] = true
			last[blk.LastID] = row.ID
			all = append(all, blk)
		}
	}
	fmt.Printf("sessions=%d messages=%d blocks=%d active=%d nested=%d degraded=%d skipped=%d ready=%d\n", s.sessions, s.messages, s.blocks, s.active, s.nested, s.degraded, s.skipped, len(all))
	if !*write {
		return
	}
	store, err := storage.Open(context.Background(), *dsn, storage.Options{})
	if err != nil {
		fail(err.Error())
	}
	defer store.Close()
	if *migrate {
		if err := store.Migrate(context.Background()); err != nil {
			fail(err.Error())
		}
	}
	ok := 0
	for _, blk := range all {
		if err := store.SaveUnitBlock(context.Background(), blk); err != nil {
			id := blk.ID()
			fmt.Fprintf(os.Stderr, "save %x: %v\n", id[:6], err)
			continue
		}
		ok++
	}
	fmt.Printf("written=%d\n", ok)
}

func load(path, session string) ([]msgRow, []blockRow, map[int64]string, error) {
	var msgs []msgRow
	q := "select m.seq, m.msg_id, m.identity, hex(c.bytes) as content_hex from messages m join content c on c.hash = m.content_hash where m.session_id = " + quote(session) + " order by m.seq"
	if err := query(path, q, &msgs); err != nil {
		return nil, nil, nil, err
	}
	var blocks []blockRow
	q = "select block_id, ord, start_seq, end_seq, active, payload_json from blocks where session_id = " + quote(session) + " order by ord"
	if err := query(path, q, &blocks); err != nil {
		return nil, nil, nil, err
	}
	var mediaRows []mediaRow
	q = "select m.seq, hex(c.bytes) as media_hex from message_media m join content c on c.hash = m.media_hash where m.session_id = " + quote(session) + " order by m.seq"
	if err := query(path, q, &mediaRows); err != nil {
		return nil, nil, nil, err
	}
	media := make(map[int64]string, len(mediaRows))
	for _, row := range mediaRows {
		media[row.Seq] = row.MediaHex
	}
	return msgs, blocks, media, nil
}

func importSession(msgs []msgRow, blocks []blockRow, media map[int64]string) ([]flatledger.Block, []bool, int, error) {
	messages := make([]core.CoreMessage, len(msgs))
	degraded := make([]bool, len(msgs))
	for i, row := range msgs {
		raw, err := hex.DecodeString(row.ContentHex)
		if err != nil {
			return nil, nil, 0, fmt.Errorf("message %d: %w", row.Seq, err)
		}
		var wrapped tsCore
		if err := json.Unmarshal(raw, &wrapped); err != nil {
			return nil, nil, 0, fmt.Errorf("message %d: %w", row.Seq, err)
		}
		messages[i] = wrapped.CoreMessage
		if len(wrapped.ImageBase64) > 0 {
			if wrapped.ImageBase64[0] == '"' {
				var inline string
				if err := json.Unmarshal(wrapped.ImageBase64, &inline); err != nil {
					return nil, nil, 0, fmt.Errorf("message %d: %w", row.Seq, err)
				}
				messages[i].ImageBase64 = inline
			} else if inline, ok := media[row.Seq]; ok {
				messages[i].ImageBase64 = inline
			} else {
				var ref mediaRef
				if err := json.Unmarshal(wrapped.ImageBase64, &ref); err != nil {
					return nil, nil, 0, fmt.Errorf("message %d: %w", row.Seq, err)
				}
				messages[i].MediaSeeds = []string{"$media:" + ref.Hash}
				degraded[i] = true
			}
		}
	}
	dropped := dropOrphans(messages)
	kept := make([]core.CoreMessage, 0, len(messages))
	keptRows := make([]msgRow, 0, len(messages))
	keptOf := make([]int, len(messages))
	droppedSeq := make(map[int64]bool)
	for i := range messages {
		if dropped[i] {
			keptOf[i] = -1
			droppedSeq[msgs[i].Seq] = true
			continue
		}
		keptOf[i] = len(kept)
		kept = append(kept, messages[i])
		keptRows = append(keptRows, msgs[i])
	}
	table, err := unit.BuildTable(kept)
	if err != nil {
		return nil, nil, 0, err
	}
	seq := make(map[int64]int, len(kept))
	for i, row := range keptRows {
		seq[row.Seq] = i
	}
	degradedUnits := make(map[int]bool)
	for i, bad := range degraded {
		if bad && keptOf[i] >= 0 {
			degradedUnits[table.UnitOf[keptOf[i]]] = true
		}
	}
	unitOf := make(map[string]int, len(kept)*2)
	for i := range kept {
		for _, id := range []string{kept[i].ID, keptRows[i].MsgID, keptRows[i].Identity} {
			if id != "" {
				unitOf[id] = table.UnitOf[i]
			}
		}
	}
	done := make(map[string]flatledger.Block, len(blocks))
	loOf := make(map[string]int, len(blocks))
	hiOf := make(map[string]int, len(blocks))
	out := make([]flatledger.Block, 0, len(blocks))
	affected := make([]bool, 0, len(blocks))
	nested := 0
	for _, row := range blocks {
		var p payload
		if err := json.Unmarshal([]byte(row.PayloadRaw), &p); err != nil {
			return nil, nil, 0, fmt.Errorf("block %s payload: %w", row.BlockID, err)
		}
		lo, hi, exact, err := blockRange(row, p, seq, unitOf, table)
		if err != nil {
			return nil, nil, 0, fmt.Errorf("block %s: %w", row.BlockID, err)
		}
		refs, err := blockRefs(p, lo, hi, table, done, loOf, hiOf)
		if err != nil {
			fmt.Fprintf(os.Stderr, "skip %s: %v\n", row.BlockID, err)
			continue
		}
		// The unit hashes are recomputed with the current identity, so the loose
		// sequence is the same sequence: store it so an imported row has the same
		// shape as one the proxy wrote.
		looseRefs := refs[:len(refs)-1]
		looseLast := refs[len(refs)-1]
		blk := flatledger.NewBlock(refs[:len(refs)-1], refs[len(refs)-1], looseRefs, looseLast, p.Summary, len(p.Summary)/4+1)
		// TS marks superseded blocks active=0. The new renderer expands a dead
		// block back to its raw messages, so importing those blocks dead makes
		// the engine re-compress every range it just replaced. Imported blocks
		// are therefore always alive, whatever the TS row says.
		blk.Alive = true
		done[row.BlockID] = blk
		loOf[row.BlockID] = lo
		hiOf[row.BlockID] = hi
		out = append(out, blk)
		bad := !exact
		if !bad {
			for u := lo; u <= hi; u++ {
				if degradedUnits[u] {
					bad = true
					break
				}
			}
		}
		if !bad {
			for s := range droppedSeq {
				if s >= row.Start && s <= row.End {
					bad = true
					break
				}
			}
		}
		affected = append(affected, bad)
		if len(p.DirectBlocks) > 0 {
			nested++
		}
	}
	return out, affected, nested, nil
}

func dropOrphans(messages []core.CoreMessage) []bool {
	dropped := make([]bool, len(messages))
	pending := make(map[string]int, len(messages))
	for i := range messages {
		id := ""
		if messages[i].ToolCallID != nil {
			id = *messages[i].ToolCallID
		}
		switch messages[i].ContentType {
		case core.ContentToolCall:
			if id == "" {
				dropped[i] = true
				continue
			}
			if _, dup := pending[id]; dup {
				dropped[i] = true
				continue
			}
			pending[id] = i
		case core.ContentToolResult:
			if id == "" {
				dropped[i] = true
				continue
			}
			if _, ok := pending[id]; !ok {
				dropped[i] = true
				continue
			}
			delete(pending, id)
		}
	}
	for _, at := range pending {
		dropped[at] = true
	}
	return dropped
}

func blockRange(row blockRow, p payload, seq map[int64]int, unitOf map[string]int, table unit.Table) (int, int, bool, error) {
	if i, ok := seq[row.Start]; ok {
		if j, ok := seq[row.End]; ok {
			lo, hi := table.UnitOf[i], table.UnitOf[j]
			if lo >= 0 && hi >= 0 && lo <= hi {
				return lo, hi, true, nil
			}
		}
	}
	lo, hi := -1, -1
	for _, id := range p.DirectMessages {
		u, ok := unitOf[id]
		if !ok || u < 0 {
			continue
		}
		if lo < 0 || u < lo {
			lo = u
		}
		if u > hi {
			hi = u
		}
	}
	if lo < 0 {
		return 0, 0, false, fmt.Errorf("range not found (seq %d..%d)", row.Start, row.End)
	}
	return lo, hi, false, nil
}

func blockRefs(p payload, lo, hi int, table unit.Table, done map[string]flatledger.Block, loOf, hiOf map[string]int) ([]flatledger.Hash, error) {
	children := make([]string, 0, len(p.DirectBlocks))
	for _, id := range p.DirectBlocks {
		if _, ok := done[id]; !ok {
			return nil, fmt.Errorf("child %s not imported", id)
		}
		if loOf[id] < lo || hiOf[id] > hi {
			return nil, fmt.Errorf("child %s outside parent", id)
		}
		children = append(children, id)
	}
	sort.Slice(children, func(i, j int) bool { return loOf[children[i]] < loOf[children[j]] })
	refs := make([]flatledger.Hash, 0, hi-lo+1)
	next := 0
	for u := lo; u <= hi; {
		if next < len(children) && loOf[children[next]] == u {
			refs = append(refs, done[children[next]].ID())
			u = hiOf[children[next]] + 1
			next++
			continue
		}
		h, ok := flatledger.FromIdentity(table.IDs[u])
		if !ok {
			return nil, fmt.Errorf("unit %d has bad id", u)
		}
		refs = append(refs, h)
		u++
	}
	if next != len(children) {
		return nil, fmt.Errorf("child ranges overlap or start inside a gap")
	}
	return refs, nil
}

func query(path, sql string, out any) error {
	cmd := exec.Command("sqlite3", "-batch", "-cmd", ".timeout 5000", path)
	cmd.Stdin = strings.NewReader(".mode json\n" + sql + ";\n")
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	body, err := cmd.Output()
	if err != nil {
		return fmt.Errorf("sqlite3: %w: %s", err, strings.TrimSpace(stderr.String()))
	}
	body = bytes.TrimSpace(body)
	if len(body) == 0 {
		return nil
	}
	if err := json.Unmarshal(body, out); err != nil {
		return fmt.Errorf("sqlite json: %w", err)
	}
	return nil
}

func quote(s string) string {
	return string(rune(39)) + strings.ReplaceAll(s, string(rune(39)), string(rune(39))+string(rune(39))) + string(rune(39))
}

func fail(message string) {
	fmt.Fprintln(os.Stderr, "bili-import-ts: "+message)
	os.Exit(1)
}
