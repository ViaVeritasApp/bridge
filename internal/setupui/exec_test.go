package setupui

import (
	"fmt"
	"strings"
	"testing"

	"bridge/internal/logx"
	"bridge/internal/pair"
)

// A refused pairing reaches the wizard as the last line `bridge pair` logged:
// the page finds which one it was and words it in English and Greek.
func TestPairRefusalsAreWordedByThePage(t *testing.T) {
	var line string
	logx.SetSink(func(l string) { line = l })
	t.Cleanup(func() { logx.SetSink(nil) })

	for err, key := range map[error]string{
		pair.ErrCodeInvalid:     "err_pair_code",
		pair.ErrTooManyAttempts: "err_pair_busy",
	} {
		logx.Error("bridge", "%v", err)
		if got := pageWorded(lastMeaningfulLine("pairing…\n" + line)); got != key {
			t.Errorf("%v: pageWorded = %q, want %q", err, got, key)
		}
		if n := strings.Count(indexHTML, "\n    "+key+":"); n != 2 {
			t.Errorf("%s is in %d languages, want English and Greek", key, n)
		}
	}

	logx.Error("bridge", "%v", fmt.Errorf("claim failed (HTTP 409): %s", `{"message":"bridges quota exceeded"}`))
	if got := pageWorded(lastMeaningfulLine(line)); got != "" {
		t.Errorf("another refusal: pageWorded = %q, want none", got)
	}
}
