package index

import (
	"context"
	"database/sql"
	"maps"
	"path/filepath"
	"testing"
)

func newRetrieverWithMock(t *testing.T) *SQLiteRetriever {
	t.Helper()
	r, err := NewSQLiteRetriever(":memory:", NewMockEmbedder())
	if err != nil {
		t.Fatalf("new: %v", err)
	}
	t.Cleanup(func() { _ = r.Close() })
	return r
}

func TestSQLiteRetriever_UpsertAndRetrieve(t *testing.T) {
	r := newRetrieverWithMock(t)
	ctx := context.Background()
	err := r.UpsertMany(ctx, "owner/repo", []Chunk{
		{Path: "main.go", Idx: 0, Content: "package main\nfunc main() { fmt.Println(\"hi\") }"},
		{Path: "util.go", Idx: 0, Content: "package util\nfunc Add(a, b int) int { return a + b }"},
		{Path: "README.md", Idx: 0, Content: "# project\nthis is a test project"},
	})
	if err != nil {
		t.Fatalf("upsert: %v", err)
	}
	// query 跟某 chunk 完全一样 → 它自己 cosine=1 排第一
	hits, err := r.Retrieve(ctx, "owner/repo", 0, "package util\nfunc Add(a, b int) int { return a + b }", 2)
	if err != nil {
		t.Fatalf("retrieve: %v", err)
	}
	if len(hits) != 2 {
		t.Fatalf("want top-2, got %d", len(hits))
	}
	if hits[0].File != "util.go" {
		t.Errorf("expected util.go first, got %s (score line %q)", hits[0].File, hits[0].Reason)
	}
}

func TestSQLiteRetriever_ScopeIsolation(t *testing.T) {
	r := newRetrieverWithMock(t)
	ctx := context.Background()
	_ = r.UpsertMany(ctx, "alice/foo", []Chunk{{Path: "x.go", Idx: 0, Content: "shared content"}})
	_ = r.UpsertMany(ctx, "bob/bar", []Chunk{{Path: "y.go", Idx: 0, Content: "shared content"}})

	a, _ := r.Retrieve(ctx, "alice/foo", 0, "shared content", 5)
	b, _ := r.Retrieve(ctx, "bob/bar", 0, "shared content", 5)
	if len(a) != 1 || a[0].File != "x.go" {
		t.Errorf("alice scope leaked: %+v", a)
	}
	if len(b) != 1 || b[0].File != "y.go" {
		t.Errorf("bob scope leaked: %+v", b)
	}
}

func TestSQLiteRetriever_UpsertConflictOverwrites(t *testing.T) {
	r := newRetrieverWithMock(t)
	ctx := context.Background()
	_ = r.UpsertMany(ctx, "s", []Chunk{{Path: "a.go", Idx: 0, Content: "version one"}})
	_ = r.UpsertMany(ctx, "s", []Chunk{{Path: "a.go", Idx: 0, Content: "version two"}})

	hits, _ := r.Retrieve(ctx, "s", 0, "version two", 5)
	if len(hits) != 1 {
		t.Fatalf("want 1 hit (overwrite), got %d", len(hits))
	}
	if hits[0].Snippet != "version two" {
		t.Errorf("overwrite failed; got snippet %q", hits[0].Snippet)
	}
}

func TestSQLiteRetriever_EmptyQuery(t *testing.T) {
	r := newRetrieverWithMock(t)
	hits, err := r.Retrieve(context.Background(), "s", 0, "", 5)
	if err != nil || hits != nil {
		t.Errorf("empty query should return (nil,nil); got=(%v,%v)", hits, err)
	}
}

func TestSQLiteRetriever_KCapping(t *testing.T) {
	r := newRetrieverWithMock(t)
	ctx := context.Background()
	for i := range 8 {
		_ = r.UpsertMany(ctx, "s", []Chunk{
			{Path: "f.go", Idx: i, Content: "chunk content " + string(rune('a'+i))},
		})
	}
	hits, _ := r.Retrieve(ctx, "s", 0, "chunk content x", 3)
	if len(hits) != 3 {
		t.Errorf("want k=3, got %d", len(hits))
	}
}

func TestEncodeDecodeVec_RoundTrip(t *testing.T) {
	in := []float32{0.1, -0.5, 1e-6, 3.14}
	out, err := decodeVec(encodeVec(in))
	if err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(out) != len(in) {
		t.Fatalf("len mismatch")
	}
	for i := range in {
		if out[i] != in[i] {
			t.Errorf("mismatch at %d: got %f want %f", i, out[i], in[i])
		}
	}
}

func TestSQLiteRetriever_OnlyRanksRepositoryAndCurrentPR(t *testing.T) {
	r := newRetrieverWithMock(t)
	ctx := context.Background()
	if err := r.UpsertMany(ctx, "o/r", []Chunk{
		{Path: "a.go", Content: "repo"},
		{Path: "a.go", Content: "first", PRNumber: 1},
		{Path: "a.go", Content: "second", PRNumber: 2},
		{Path: "a.go", Content: "updated", PRNumber: 1},
	}); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		pr   int
		want map[int]string
	}{
		{0, map[int]string{0: "repo"}},
		{1, map[int]string{0: "repo", 1: "updated"}},
		{2, map[int]string{0: "repo", 2: "second"}},
		{3, map[int]string{0: "repo"}},
	} {
		// The exact match from PR #2 must not use up a top-K slot in other reviews.
		hits, err := r.Retrieve(ctx, "O/R", tc.pr, "second", len(tc.want))
		if err != nil {
			t.Fatal(err)
		}
		got := make(map[int]string)
		for _, hit := range hits {
			got[hit.PRNumber] = hit.Snippet
		}
		if !maps.Equal(got, tc.want) {
			t.Errorf("PR #%d: got %v, want %v", tc.pr, got, tc.want)
		}
	}
}

func TestNewSQLiteRetriever_RejectsNilEmbedder(t *testing.T) {
	_, err := NewSQLiteRetriever(":memory:", nil)
	if err == nil {
		t.Error("expected err on nil embedder")
	}
}

// 回归：GitHub owner/repo 大小写不敏感，scope 也应大小写无关；
// 修复前大写索引 + 小写检索命中 0，导致 L4 召回落空。
func TestSQLiteRetriever_ScopeCaseInsensitive(t *testing.T) {
	r := newRetrieverWithMock(t)
	ctx := context.Background()
	if err := r.UpsertMany(ctx, "Ecstasoy/LGTM", []Chunk{
		{Path: "main.go", Idx: 0, Content: "package main\nfunc main() {}"},
	}); err != nil {
		t.Fatalf("upsert: %v", err)
	}
	hits, err := r.Retrieve(ctx, "ecstasoy/lgtm", 0, "package main\nfunc main() {}", 4)
	if err != nil {
		t.Fatalf("retrieve: %v", err)
	}
	if len(hits) != 1 || hits[0].File != "main.go" {
		t.Fatalf("case-insensitive scope failed: got %d hits %+v", len(hits), hits)
	}
}

func TestSQLiteRetriever_IgnoresLegacyChunksAcrossReopens(t *testing.T) {
	path := filepath.Join(t.TempDir(), "rag.db")
	seed, err := sql.Open("sqlite3", path)
	if err != nil {
		t.Fatal(err)
	}
	_, err = seed.Exec(`
		CREATE TABLE chunks (scope TEXT, path TEXT, idx INTEGER, content TEXT,
			embedding BLOB, pr_number INTEGER DEFAULT 0, PRIMARY KEY(scope, path, idx));
		INSERT INTO chunks VALUES ('o/r', 'a.go', 0, 'unknown origin', x'00000000', 0),
		                          ('o/r', 'b.go', 0, 'old PR', x'00000000', 1);`)
	if err != nil {
		t.Fatal(err)
	}
	if err := seed.Close(); err != nil {
		t.Fatal(err)
	}

	ctx := context.Background()
	for i := range 2 {
		r, err := NewSQLiteRetriever(path, NewMockEmbedder())
		if err != nil {
			t.Fatal(err)
		}
		hits, err := r.Retrieve(ctx, "o/r", 1, "fresh", 5)
		if err != nil || len(hits) != i || (i == 1 && hits[0].Snippet != "fresh") {
			t.Fatalf("open %d: hits=%+v err=%v", i, hits, err)
		}
		if i == 0 {
			if err := r.UpsertMany(ctx, "O/R", []Chunk{{Path: "a.go", Content: "fresh"}}); err != nil {
				t.Fatal(err)
			}
		}
		if err := r.Close(); err != nil {
			t.Fatal(err)
		}
	}
}
