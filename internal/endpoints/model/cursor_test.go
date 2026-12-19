package model

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"runtime"
	"strconv"
	"strings"
	"testing"

	"github.com/klauspost/compress/zstd"

	api "github.com/andrewmccall/sproozi/api/v1alpha1"
)

// rebuild decodes a value through the cursor as encoding/json does into any.
func rebuild(c *cursor) any {
	switch {
	case c.enter('['):
		list := []any{}
		for c.next() {
			list = append(list, rebuild(c))
		}
		return list
	case c.enter('{'):
		object := map[string]any{}
		for c.next() {
			object[string(c.key())] = rebuild(c)
		}
		return object
	}
	raw := c.skip()
	if value, ok := text(raw); ok {
		return value
	}
	var value any
	_ = json.Unmarshal(raw, &value)
	return value
}

// The cursor reads every valid JSON value as encoding/json does, so a check
// cannot read a request differently from the decoders around it.
func FuzzCursorReadsJSONAsTheDecoderDoes(f *testing.F) {
	for _, seed := range []string{` { "a" : [ 1 , -2.5e3 , true , null , { } , [ ] ] , "b" : "c" } `, `"\\\"{[\u00e9\ud800"`, `{"\u0074ype":"x\\"}`,
		"{\"k\xff\":\"v\xff\"}", `[[],[[]],{"":{"":""}}]`, `0`} {
		f.Add([]byte(seed))
	}
	f.Fuzz(func(t *testing.T, data []byte) {
		var want any
		if json.Unmarshal(data, &want) != nil {
			return
		}
		c := cursor{data: data}
		if got := rebuild(&c); !reflect.DeepEqual(got, want) || c.peek() != 0 {
			t.Fatalf("%q: read %#v, want %#v", data, got, want)
		}
		c = cursor{data: data}
		if raw := c.skip(); !bytes.Equal(raw, bytes.Trim(data, " \t\r\n")) {
			t.Fatalf("%q: skipped %q", data, raw)
		}
	})
}

// allocated is the heap f allocates, in bytes.
func allocated(f func()) uint64 {
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	f()
	runtime.ReadMemStats(&after)
	return after.TotalAlloc - before.TotalAlloc
}

// newScannerCost is what json.Valid allocates for body when encoding/json's
// pool holds no scanner: its stack, which grows with the body's depth.
func newScannerCost(body []byte) uint64 {
	runtime.GC()
	runtime.GC() // a pool keeps its items through one collection
	return allocated(func() { _ = json.Valid(body) })
}

// The sandbox chooses the shape of a request body, so the checks on one must
// not cost many times its bytes whatever its shape. Decoding these bodies
// into maps and slices allocated 60 to 470 bytes for each byte of the body,
// and over 10,000 for the tool results nested in each other.
// Allocation is what is measured: it does not depend on the collector, and no
// check can hold more than it allocates.
func TestRequestChecksAllocateInProportionToTheBody(t *testing.T) {
	const size = 128 << 10
	// fill repeats entry between the rest of a request and its end.
	fill := func(open, entry, end string) string {
		open = `{"model":"m","max_tokens":1,"store":false,"stream":true,` + open
		return open + strings.TrimSuffix(strings.Repeat(entry, (size-len(open)-len(end))/len(entry)), ",") + end
	}
	var names strings.Builder
	for i := 0; names.Len() < size; i++ {
		names.WriteString(`"` + strconv.FormatInt(int64(i), 36) + `x":0,`)
	}
	wide := strings.TrimSuffix(names.String(), ",") + "}"
	chain := strings.Repeat(`{"":`, 9000) + "0" + strings.Repeat("}", 9000) + ","
	results := 2000
	nested := `{"model":"m","max_tokens":1,"messages":[{"role":"user","content":` + strings.Repeat(`[{"type":"tool_result","content":`, results) +
		`"` + strings.Repeat("a", size/2) + `"` + strings.Repeat(`}]`, results) + `}]}`
	h := NewAnthropicHandler(HandlerConfig{})
	for name, body := range map[string]string{
		"deep system":         fill(`"system":[`, chain, `]}`),
		"deep tool results":   nested,
		"empty blocks":        fill(`"system":[`, `{},`, `]}`),
		"one-key blocks":      fill(`"input":[`, `{"":0},`, `]}`),
		"one-key messages":    fill(`"messages":[`, `{"":0},`, `]}`),
		"numbers":             fill(`"input":[`, `0,`, `]}`),
		"empty tools":         fill(`"tools":[`, `{},`, `]}`),
		"one-key tools":       fill(`"tools":[`, `{"":0},`, `]}`),
		"many fields":         `{"model":"m","max_tokens":1,` + wide,
		"many content fields": `{"model":"m","max_tokens":1,"system":{` + wide + `}`,
		"many thread fields":  `{"model":"m","max_tokens":1,"thread":{` + wide + `}`,
		"escaped by HTML":     fill(`"system":"`, `<`, `"}`),
	} {
		t.Run(name, func(t *testing.T) {
			raw := []byte(body)
			if err := unambiguousJSON(raw); err != nil {
				t.Fatal(err)
			}
			messages := httptest.NewRequest(http.MethodPost, "https://api.anthropic.com/v1/messages", nil)
			responses := httptest.NewRequest(http.MethodPost, "https://api.openai.com/v1/responses", nil)
			used := allocated(func() {
				_ = validateAnthropicRequest(messages, raw, true)
				_ = validateChatGPTRequest(responses, raw, 0)
				_ = withServiceTier(raw, "default")
				_ = detachedWork(raw)
				for path := range operations {
					_, _ = h.planReservation(raw, path, api.EndpointBudget{MaxUnits: 1 << 40})
				}
			})
			most := 8 * uint64(len(raw))
			if raceDetector {
				// sync.Pool drops items at random here, so each of the checks' 16 json.Valid calls may grow a new scanner.
				most += 16 * newScannerCost(raw)
			}
			if used > most {
				t.Errorf("the checks allocated %.1f bytes for each byte of the body, want at most %.1f",
					float64(used)/float64(len(raw)), float64(most)/float64(len(raw)))
			}
		})
	}
}

// Refusing ambiguous keys remembers the names of each open object. A chain of
// small objects must not cost a map on the heap for each of them.
func TestAmbiguityCheckAllocatesInProportionToTheBody(t *testing.T) {
	chain := strings.Repeat(`{"":`, 9000) + "0" + strings.Repeat("}", 9000)
	body := []byte(`{"system":[` + strings.TrimSuffix(strings.Repeat(chain+",", 5), ",") + `]}`)
	var err error
	used := allocated(func() { err = unambiguousJSON(body) })
	if perByte := float64(used) / float64(len(body)); err != nil || perByte > 60 {
		t.Errorf("err = %v; the check allocated %.1f bytes for each byte of the body, want at most 60", err, perByte)
	}
}

// A zstd body declares the window its decoder keeps. Decoding allocates for
// the bytes it decodes, never the window a tiny body declares.
func TestZstdBodyCostsItsBytesNotItsWindow(t *testing.T) {
	encode := func(body []byte, options ...zstd.EOption) *http.Request {
		var out bytes.Buffer
		w, err := zstd.NewWriter(&out, options...)
		if err != nil {
			t.Fatal(err)
		}
		// Two writes with a flush make a frame that states no content size.
		_, _ = w.Write(body[:1])
		_ = w.Flush()
		_, _ = w.Write(body[1:])
		if err := w.Close(); err != nil {
			t.Fatal(err)
		}
		r := httptest.NewRequest(http.MethodPost, "https://api.openai.com/v1/responses", &out)
		r.Header.Set("Content-Encoding", "zstd")
		return r
	}
	small := []byte(`{"model":"m"}`)
	r := encode(small, zstd.WithWindowSize(maxZstdWindow))
	var decoded []byte
	var err error
	if used := allocated(func() { decoded, err = decodedBody(r) }); err != nil || !bytes.Equal(decoded, small) || used > 4<<20 {
		t.Errorf("decoded %q, %v with %d bytes allocated, want at most 4 MiB", decoded, err, used)
	}
	if _, err := decodedBody(encode(small, zstd.WithWindowSize(2*maxZstdWindow))); err == nil {
		t.Error("a window over the limit was accepted")
	}
	full := bytes.Repeat([]byte("a"), maxModelBodyBytes)
	if decoded, err := decodedBody(encode(full)); err != nil || len(decoded) != len(full) {
		t.Errorf("a body at the limit: %d bytes, %v", len(decoded), err)
	}
	if _, err := decodedBody(encode(append(full, 'a'))); err == nil {
		t.Error("a body over the limit was accepted")
	}
}
