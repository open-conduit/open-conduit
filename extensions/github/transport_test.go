package github

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"maps"
	"math/rand/v2"
	"net/http"
	"reflect"
	"runtime"
	"slices"
	"strconv"
	"testing"
	"time"
)

// noise is a body that packs no smaller, the same for the same seed.
func noise(size int, seed uint64) []byte {
	r, out := rand.New(rand.NewPCG(seed, 0)), make([]byte, size)
	for i := range out {
		out[i] = byte(r.Uint32())
	}
	return out
}

// weighing is an answer to keep that weighs this much.
func weighing(key string, weight int) *cached {
	c := &cached{key: key}
	c.packed = make([]byte, weight-c.weight())
	return c
}

// The answers kept for conditional requests stay within their room, the ones
// asked for longest ago going first, and one kept again counts once.
func TestConditionalCacheIsBounded(t *testing.T) {
	client := newTransport(nil, "api.github.com", nil, nil)
	defer runtime.KeepAlive(client) // its room goes with it
	tr := client.budgets.kept
	const third = clientRoom / 3
	for _, key := range []string{"a", "b", "c", "a"} {
		tr.store(weighing(key, third))
	}
	if tr.bytes != 3*third || tr.order.Len() != 3 {
		t.Fatalf("%d bytes in %d answers", tr.bytes, tr.order.Len())
	}
	tr.store(weighing("d", third))
	tr.store(weighing("too big", clientRoom+1))
	for key, want := range map[string]bool{"a": true, "b": false, "c": true, "d": true, "too big": false} {
		if got := tr.lookup(key) != nil; got != want {
			t.Errorf("%s kept: %v, want %v", key, got, want)
		}
	}
	// Short answers fill the room too: their keys and headers count.
	for i := range clientRoom / cachedOverhead {
		tr.store(&cached{key: strconv.Itoa(i)})
	}
	sum := 0
	for _, el := range tr.cache {
		sum += el.Value.(*cached).weight()
	}
	if tr.bytes > clientRoom || tr.bytes < clientRoom-2*cachedOverhead || tr.bytes != sum || tr.order.Len() != len(tr.cache) {
		t.Fatalf("%d bytes in %d answers, which weigh %d", tr.bytes, tr.order.Len(), sum)
	}
}

// However many clients there are, their answers stay within the room for them
// all.
func TestManyClientsStayWithinTheRoomForAll(t *testing.T) {
	b := NewBudgets()
	var clients []*transport
	for range 20 {
		clients = append(clients, newTransport(nil, "api.github.com", nil, b))
	}
	most := 0
	for i := range 3 * totalRoom >> 20 {
		b.kept.store(weighing(strconv.Itoa(i), 1<<20))
		most = max(most, b.kept.bytes)
	}
	if most != totalRoom {
		t.Fatalf("20 clients kept %d bytes at most, want %d", most, totalRoom)
	}
	runtime.KeepAlive(clients)
}

// An answer comes back from the store as it was: every header and the whole
// body, whether it packs well, badly or is empty.
func TestAKeptAnswerComesBackWhole(t *testing.T) {
	req, err := http.NewRequest(http.MethodGet, "https://api.github.com/repos/o/r/pulls", nil)
	if err != nil {
		t.Fatal(err)
	}
	for name, body := range map[string][]byte{"check runs": checkRunsJSON(1), "noise": noise(100<<10, 1), "empty": {}} {
		header := gitHubHeader(req, body)
		header["Link"] = []string{`<https://api.github.com/repos/o/r/pulls?page=2>; rel="next"`, "second: value"}
		c := &cached{status: http.StatusOK}
		c.pack(header, body)
		for range 2 {
			res, err := c.response(req)
			if err != nil {
				t.Fatal(err)
			}
			got, err := io.ReadAll(res.Body)
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(got, body) || res.ContentLength != int64(len(body)) || res.StatusCode != http.StatusOK {
				t.Errorf("%s: %d bytes of body, %d said, status %d; want %d", name, len(got), res.ContentLength, res.StatusCode, len(body))
			}
			if !reflect.DeepEqual(res.Header, header) {
				t.Errorf("%s: header %v, want %v", name, slices.Sorted(maps.Keys(res.Header)), slices.Sorted(maps.Keys(header)))
			}
			res.Header.Set("Link", "changed by the caller")
		}
	}
}

// An answer the store dropped, or that is too big for it, is read again in
// full, and is the right one.
func TestAnAnswerNotKeptIsReadAgainInFull(t *testing.T) {
	bodies := map[string][]byte{"/small": []byte(`[{"number":1}]`), "/big": noise(clientRoom+1, 1), "/longest": bytes.Repeat([]byte("0123456789abcdef"), maxReadToKeep/16+1)}
	for i := range 3 {
		bodies["/other"+strconv.Itoa(i)] = noise(clientRoom/2, uint64(i+2))
	}
	var status int
	tr := newTransport(answering(func(req *http.Request) *http.Response {
		body := bodies[req.URL.Path]
		header := http.Header{"Etag": {fmt.Sprintf(`"%s-%d"`, req.URL.Path[1:], len(body))}}
		status = http.StatusOK
		if req.Header.Get("If-None-Match") == header.Get("Etag") {
			status, body = http.StatusNotModified, nil
		}
		return &http.Response{StatusCode: status, Header: header, Body: io.NopCloser(bytes.NewReader(body)), Request: req}
	}), "api.github.com", time.Now, nil)
	defer runtime.KeepAlive(tr)
	read := func(path string, want int) {
		t.Helper()
		req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, "https://api.github.com"+path, nil)
		if err != nil {
			t.Fatal(err)
		}
		res, err := tr.RoundTrip(req)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		got, err := io.ReadAll(res.Body)
		if err != nil {
			t.Fatal(err)
		}
		if status != want || res.StatusCode != http.StatusOK || !bytes.Equal(got, bodies[path]) {
			t.Fatalf("%s: GitHub answered %d, want %d; the caller got %d and %d bytes of %d", path, status, want, res.StatusCode, len(got), len(bodies[path]))
		}
	}
	read("/small", http.StatusOK)
	read("/small", http.StatusNotModified)
	for _, path := range []string{"/big", "/longest"} {
		read(path, http.StatusOK)
		read(path, http.StatusOK)
	}
	read("/small", http.StatusNotModified) // what isn't kept pushes nothing out
	for i := range 3 {
		read("/other"+strconv.Itoa(i), http.StatusOK)
	}
	read("/small", http.StatusOK)
	read("/small", http.StatusNotModified)
}
