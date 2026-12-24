package server

import (
	"encoding/json"
	"reflect"
	"testing"

	"harness/internal/store"
)

// Compare against the original JSON map semantics, including duplicate
// keys and the canonical encoding of output from a single delta.
func FuzzCompactEvents(f *testing.F) {
	for _, raw := range []string{
		`{"text":"plain"}`, `{"text":""}`, `{"text":"мир & < >"}`, `{"text":"a\n\"\\\u2028"}`,
		` {"text": "a"} `, `{"text":"x","more":"y"}`, `{"text":"x","text":"y"}`,
		`{"text":null}`, `{"text":2}`, `{"Text":"x"}`, `{"text":"` + "\xff" + `"}`,
		`{"text":"` + "\n" + `"}`, `{"text":"}`, `null`, `{}`, "",
	} {
		f.Add(raw)
	}
	f.Fuzz(func(t *testing.T, raw string) {
		input := []store.Event{
			{Seq: 11, Type: "thought_delta", AgentID: "a", Payload: []byte(`{"text":"L"}`)},
			{Seq: 6, Type: "thought_delta", AgentID: "a", Payload: []byte(raw)},
			{Seq: 7, Type: "thought_delta", AgentID: "a", Payload: []byte(`{"text":"R"}`)},
			{Seq: 8, Type: "thought_delta", AgentID: "b", Payload: []byte(`{"text":"X"}`)},
			{Seq: 9, Type: "text_delta", AgentID: "b", Payload: []byte(`{"text":"Y"}`)},
			{Seq: 10, Type: "turn_completed", AgentID: "b"},
		}
		want := append([]store.Event(nil), input...)
		var payload map[string]*string
		if json.Unmarshal([]byte(raw), &payload) == nil && len(payload) == 1 && payload["text"] != nil {
			want = want[2:]
			want[0].Payload, _ = json.Marshal(map[string]string{"text": "L" + *payload["text"] + "R"})
		}
		got, last := compactEvents(input)
		if last != 11 || !reflect.DeepEqual(got, want) {
			t.Fatalf("raw %q: cursor %d, got %#v, want %#v", raw, last, got, want)
		}
	})
}
