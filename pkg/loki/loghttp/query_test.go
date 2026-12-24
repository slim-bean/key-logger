package loghttp

import (
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"
)

// Drive the complete application decoder, including nested ObjectEach/ArrayEach
// scans and label/entry unescaping. Offsets are relative to the first byte after
// a string's opening quote, where the dependency's eight-byte scanner starts.
// Expected strings are handwritten, not decoded by the dependency under test.
// All data is synthetic.
func TestQueryResponseUnmarshalJSONScannerBoundaries(t *testing.T) {
	for _, offset := range []int{7, 8, 9, 15, 16, 17} {
		for _, tc := range []struct {
			name    string
			raw     string
			decoded string
		}{
			{name: "closing_quote"},
			{name: "escaped_quote", raw: `\"tail`, decoded: `"tail`},
			{name: "even_backslashes_before_close", raw: `\\\\`, decoded: `\\`},
			{name: "odd_backslashes_before_quote", raw: `\\\"tail`, decoded: `\"tail`},
			{name: "structural_characters", raw: `}],[{:\"tail`, decoded: `}],[{:"tail`},
			{name: "unicode_and_newline", raw: `\uD83D\uDE00\nend`, decoded: "😀\nend"},
		} {
			t.Run(fmt.Sprintf("offset_%d/%s", offset, tc.name), func(t *testing.T) {
				padding := strings.Repeat("x", offset)
				token := `"` + padding + tc.raw + `"`
				decoded := padding + tc.decoded
				// ObjectEach already decodes keys: literal backslashes must not
				// be interpreted as a second JSON escape by LabelSet.
				keyToken := `"` + padding + `\u006b\"\\tail[]{}:"`
				key := padding + `k"\tail[]{}:`
				// Unknown nested fields exercise block skipping; reordered fields,
				// subsequent entries and a second stream expose lost scan position.
				payload := []byte(`{"ignored":{"text":` + token + `,"nested":[{"fake":"} ] \" :"}]},` +
					`"status":"success","data":{"result":[` +
					`{"stream":{` + keyToken + `:` + token + `,"job":"fixture"},` +
					`"values":[["1",` + token + `],["2","following"]]},` +
					`{"values":[["-3","second"]],"stream":{"job":"second"}}],` +
					`"resultType":"streams"}}`)
				if !json.Valid(payload) {
					t.Fatalf("invalid test fixture: %s", payload)
				}
				want := QueryResponse{
					Status: QueryStatusSuccess,
					Data: QueryResponseData{
						ResultType: ResultTypeStream,
						Result: Streams{
							{
								Labels: LabelSet{key: decoded, "job": "fixture"},
								Entries: []Entry{
									{Timestamp: time.Unix(0, 1), Line: decoded},
									{Timestamp: time.Unix(0, 2), Line: "following"},
								},
							},
							{
								Labels:  LabelSet{"job": "second"},
								Entries: []Entry{{Timestamp: time.Unix(0, -3), Line: "second"}},
							},
						},
					},
				}
				var got QueryResponse
				if err := got.UnmarshalJSON(payload); err != nil {
					t.Fatal(err)
				}
				if !reflect.DeepEqual(got, want) {
					t.Fatalf("decoded response = %#v (%#v), want %#v (%#v)", got, got.Data.Result, want, want.Data.Result)
				}
			})
		}
	}
}

// Check errors the decoder actually promises to propagate: malformed string
// escapes in labels/entries and missing closing tokens. This does not claim
// complete JSON/schema validation by the application decoder.
func TestQueryResponseUnmarshalJSONScannerErrors(t *testing.T) {
	for _, tc := range []struct {
		name string
		raw  string
	}{
		{name: "label_key_escape", raw: `{"stream":{"bad\q":"value"},"values":[]}`},
		{name: "label_value_escape", raw: `{"stream":{"job":"bad\q"},"values":[]}`},
		{name: "entry_escape", raw: `{"stream":{"job":"fixture"},"values":[["1","bad\q"]]}`},
		{name: "unterminated_entry", raw: `{"stream":{"job":"fixture"},"values":[["1","unterminated`},
		{name: "unterminated_labels", raw: `{"stream":{"job":"unterminated`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			payload := []byte(`{"status":"success","data":{"resultType":"streams","result":[` + tc.raw + `]}}`)
			if json.Valid(payload) {
				t.Fatalf("error fixture unexpectedly valid: %s", payload)
			}
			var got QueryResponse
			if err := got.UnmarshalJSON(payload); err == nil {
				t.Fatalf("accepted malformed response: %s", payload)
			}
		})
	}
}
