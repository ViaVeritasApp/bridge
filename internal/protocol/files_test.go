package protocol

import (
	"encoding/json"
	"testing"
)

func TestPutSourceOne(t *testing.T) {
	cases := map[string]bool{
		`{}`:                                false,
		`{"content":""}`:                    true,
		`{"file_id":"f"}`:                   true,
		`{"url":"https://x"}`:               true,
		`{"transfer_id":"t"}`:               true,
		`{"content":"a","url":"https://x"}`: false,
	}
	for raw, want := range cases {
		var s PutSource
		if err := json.Unmarshal([]byte(raw), &s); err != nil {
			t.Fatal(err)
		}
		if s.One() != want {
			t.Errorf("%s: One() = %v, want %v", raw, s.One(), want)
		}
	}
}
