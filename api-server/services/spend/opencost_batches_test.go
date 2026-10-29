package spend

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
)

type visited struct {
	set  int
	name string
}

func collect(out *[]visited) allocationVisitor {
	return func(set int, name string, alloc json.RawMessage) error {
		*out = append(*out, visited{set, name})
		return nil
	}
}

func TestDecodeAllocationResponse(t *testing.T) {
	t.Run("sets and entries in order", func(t *testing.T) {
		var got []visited
		body := `{"code":200,"data":[{"ns/a":{"totalCost":1},"ns/b":{"totalCost":2}},{"ns/a":{"totalCost":3}}]}` + "\n"
		n, err := decodeAllocationResponse(json.NewDecoder(strings.NewReader(body)), collect(&got))
		if err != nil || n != 3 {
			t.Fatalf("n=%d err=%v", n, err)
		}
		want := []visited{{0, "ns/a"}, {0, "ns/b"}, {1, "ns/a"}}
		for i := range want {
			if got[i] != want[i] {
				t.Fatalf("visited %v, want %v", got, want)
			}
		}
	})
	t.Run("error code fails the call wherever it appears", func(t *testing.T) {
		for _, body := range []string{`{"code":500,"data":null,"message":"x"}`, `{"data":null,"code":500}`} {
			var got []visited
			if _, err := decodeAllocationResponse(json.NewDecoder(strings.NewReader(body)), collect(&got)); err == nil {
				t.Fatalf("%s: want error", body)
			}
		}
	})
	t.Run("code after data", func(t *testing.T) {
		var got []visited
		n, err := decodeAllocationResponse(json.NewDecoder(strings.NewReader(`{"data":[{"ns/a":{}}],"code":200}`)), collect(&got))
		if err != nil || n != 1 {
			t.Fatalf("n=%d err=%v", n, err)
		}
	})
	t.Run("null and empty data", func(t *testing.T) {
		for _, body := range []string{`{"code":200,"data":null}`, `{"code":200,"data":[]}`, `{"code":200,"data":[{}]}`, `{"code":200,"data":[null]}`} {
			var got []visited
			n, err := decodeAllocationResponse(json.NewDecoder(strings.NewReader(body)), collect(&got))
			if err != nil || n != 0 {
				t.Fatalf("%s: n=%d err=%v", body, n, err)
			}
		}
	})
	t.Run("unknown keys skipped", func(t *testing.T) {
		var got []visited
		n, err := decodeAllocationResponse(json.NewDecoder(strings.NewReader(`{"code":200,"warning":{"x":[1]},"data":[{"ns/a":{}}]}`)), collect(&got))
		if err != nil || n != 1 {
			t.Fatalf("n=%d err=%v", n, err)
		}
	})
	t.Run("truncated body is an error", func(t *testing.T) {
		var got []visited
		if _, err := decodeAllocationResponse(json.NewDecoder(strings.NewReader(`{"code":200,"data":[{"ns/a":{"totalCost":1},"ns/b":{"tot`)), collect(&got)); err == nil {
			t.Fatal("want error on a cut-off body")
		}
	})
	t.Run("visitor error stops decoding", func(t *testing.T) {
		boom := errors.New("boom")
		_, err := decodeAllocationResponse(json.NewDecoder(strings.NewReader(`{"code":200,"data":[{"ns/a":{},"ns/b":{}}]}`)),
			func(int, string, json.RawMessage) error { return boom })
		if !errors.Is(err, boom) {
			t.Fatalf("err=%v", err)
		}
	})
}

type postedBatch struct {
	start, end int64
	node       string
	names      []string
}

func recordPosts(out *[]postedBatch, failOn int) func(start, end int64, node, service json.RawMessage) error {
	return func(start, end int64, node, service json.RawMessage) error {
		if len(*out)+1 == failOn {
			return errors.New("collector down")
		}
		var sets []map[string]json.RawMessage
		if err := json.Unmarshal(service, &sets); err != nil {
			return err
		}
		b := postedBatch{start: start, end: end, node: string(node)}
		for _, s := range sets {
			for name := range s {
				b.names = append(b.names, name)
			}
		}
		*out = append(*out, b)
		return nil
	}
}

func feed(t *testing.T, p *spendPoster, set int, names ...string) {
	t.Helper()
	for _, n := range names {
		if err := p.add(set, n, json.RawMessage(`{"totalCost":1}`)); err != nil {
			t.Fatal(err)
		}
	}
}

func TestSpendPosterBatches(t *testing.T) {
	const start, end = int64(1000), int64(2000)
	node := json.RawMessage(`[{"node-1":{"totalCost":5}}]`)

	t.Run("only the last batch carries the real end date, node goes once", func(t *testing.T) {
		var posts []postedBatch
		p := newSpendPoster(start, end, node, recordPosts(&posts, 0))
		p.batchSize = 2
		feed(t, p, 0, "a", "b", "c", "d", "e")
		stored, err := p.finish()
		if err != nil || !stored {
			t.Fatalf("stored=%v err=%v", stored, err)
		}
		if len(posts) != 3 {
			t.Fatalf("got %d posts, want 3", len(posts))
		}
		total := 0
		for i, b := range posts {
			total += len(b.names)
			wantEnd := start
			if i == len(posts)-1 {
				wantEnd = end
			}
			if b.start != start || b.end != wantEnd {
				t.Fatalf("post %d: start=%d end=%d, want %d/%d", i, b.start, b.end, start, wantEnd)
			}
			if (i == 0) != (b.node == string(node)) || (i > 0 && b.node != "[]") {
				t.Fatalf("post %d: node=%s", i, b.node)
			}
		}
		if total != 5 {
			t.Fatalf("posted %d allocations, want 5", total)
		}
	})

	t.Run("a failed batch never sends the real end date", func(t *testing.T) {
		var posts []postedBatch
		p := newSpendPoster(start, end, node, recordPosts(&posts, 2))
		p.batchSize = 2
		for _, n := range []string{"a", "b", "c", "d", "e", "f"} {
			if err := p.add(0, n, json.RawMessage(`{}`)); err != nil {
				break
			}
		}
		_, _ = p.finish()
		for _, b := range posts {
			if b.end == end {
				t.Fatalf("a batch after the failure was stored with the real end date: %+v", posts)
			}
		}
	})

	t.Run("nodes only", func(t *testing.T) {
		var posts []postedBatch
		p := newSpendPoster(start, end, node, recordPosts(&posts, 0))
		stored, err := p.finish()
		if err != nil || !stored || len(posts) != 1 || posts[0].end != end || posts[0].node != string(node) {
			t.Fatalf("stored=%v err=%v posts=%+v", stored, err, posts)
		}
	})

	t.Run("nothing to store", func(t *testing.T) {
		var posts []postedBatch
		p := newSpendPoster(start, end, json.RawMessage("[]"), recordPosts(&posts, 0))
		stored, err := p.finish()
		if err != nil || stored || len(posts) != 0 {
			t.Fatalf("stored=%v err=%v posts=%+v", stored, err, posts)
		}
	})

	t.Run("sets never share a batch", func(t *testing.T) {
		var posts []postedBatch
		p := newSpendPoster(start, end, json.RawMessage("[]"), recordPosts(&posts, 0))
		feed(t, p, 0, "ns/a")
		feed(t, p, 1, "ns/a")
		if _, err := p.finish(); err != nil {
			t.Fatal(err)
		}
		if len(posts) != 2 || len(posts[0].names) != 1 || len(posts[1].names) != 1 {
			t.Fatalf("posts=%+v, want the two same-named allocations in separate batches", posts)
		}
	})
}

func TestForEachAllocationInventoryShape(t *testing.T) {
	var got []visited
	n, err := forEachAllocation(json.RawMessage(`[{"ns/a":{},"ns/b":{}}]`), collect(&got))
	if err != nil || n != 2 {
		t.Fatalf("n=%d err=%v", n, err)
	}
	if n, err := forEachAllocation(json.RawMessage(`[]`), collect(&got)); err != nil || n != 0 {
		t.Fatalf("empty: n=%d err=%v", n, err)
	}
}
