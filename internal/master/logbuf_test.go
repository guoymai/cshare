package master

import "testing"

func TestLogBufferRingAndAfter(t *testing.T) {
	b := newLogBuffer(3)
	for _, s := range []string{"a", "b", "c", "d"} {
		b.add(s)
	}
	entries, seq, _ := b.snapshot(0)
	if seq != 4 || len(entries) != 3 {
		t.Fatalf("want 3 entries seq=4, got %d entries seq=%d", len(entries), seq)
	}
	if entries[0].Text != "b" || entries[2].Text != "d" {
		t.Fatalf("unexpected content: %+v", entries)
	}
	// after filters by seq, including entries that were already trimmed
	entries, _, _ = b.snapshot(3)
	if len(entries) != 1 || entries[0].Text != "d" || entries[0].Seq != 4 {
		t.Fatalf("after=3: %+v", entries)
	}
	entries, _, _ = b.snapshot(99)
	if len(entries) != 0 {
		t.Fatalf("after=99 should be empty, got %d", len(entries))
	}
}

func TestLogBufferClear(t *testing.T) {
	b := newLogBuffer(10)
	b.add("one")
	b.add("two")
	_, seqBefore, genBefore := b.snapshot(0)
	b.clear()
	entries, seq, gen := b.snapshot(0)
	if len(entries) != 0 {
		t.Fatalf("entries after clear: %+v", entries)
	}
	if gen != genBefore+1 {
		t.Fatalf("gen should bump on clear: %d -> %d", genBefore, gen)
	}
	if seq != seqBefore {
		t.Fatalf("seq should stay monotonic across clear: %d -> %d", seqBefore, seq)
	}
	// new entries continue after the old seq so stale clients still see them
	b.add("three")
	entries, _, gen = b.snapshot(seqBefore)
	if len(entries) != 1 || entries[0].Text != "three" || entries[0].Seq != seqBefore+1 {
		t.Fatalf("entry after clear: %+v", entries)
	}
	if entries[0].Time == 0 {
		t.Fatal("entry should carry a timestamp")
	}
	if gen == genBefore {
		t.Fatal("gen should still differ after adding")
	}
}
