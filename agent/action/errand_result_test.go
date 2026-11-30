package action

import (
	"encoding/json"
	"strings"
	"testing"

	boshlog "github.com/cloudfoundry/bosh-utils/logger"

	boshhandler "github.com/cloudfoundry/bosh-agent/v2/handler"
)

const testBudget = 900 * 1024

func encodedLen(t *testing.T, s string) int {
	t.Helper()
	b, err := json.Marshal(s)
	if err != nil {
		t.Fatal(err)
	}
	return len(b) - 2
}

func TestJSONStringCostMatchesEncodingJSON(t *testing.T) {
	for _, s := range []string{"", "plain", "\"\\\n\r\t\b\f", "\x01\x1f<>&", "\u2028\u2029", "\xff\xfe", "é漢🙂", "a\x00b"} {
		if got, want := jsonStringCost(s), encodedLen(t, s); got != want {
			t.Errorf("%q: cost %d, json %d", s, got, want)
		}
	}
}

func TestFitErrandOutputKeepsOutputUnderTheBudget(t *testing.T) {
	out := strings.Repeat("x", testBudget-10)
	stdout, stderr := fitErrandOutput(errandOutput{text: out}, errandOutput{text: "0123456789"}, testBudget)
	if stdout != out || stderr != "0123456789" {
		t.Fatal("output under the budget changed")
	}
}

func TestFitErrandOutputGivesStderrItsShareFirst(t *testing.T) {
	stdout, stderr := fitErrandOutput(
		errandOutput{text: strings.Repeat("o\n", testBudget)},
		errandOutput{text: strings.Repeat("e\n", testBudget)},
		testBudget,
	)
	if !strings.HasPrefix(stderr, "[") || encodedLen(t, stderr) > errandResultStderrShare {
		t.Fatalf("stderr has %d encoded bytes", encodedLen(t, stderr))
	}
	if total := encodedLen(t, stdout) + encodedLen(t, stderr); total > testBudget || total < testBudget-100 {
		t.Fatalf("total %d", total)
	}
}

func TestFitErrandOutputGivesStdoutWhatStderrDoesNotUse(t *testing.T) {
	stdout, stderr := fitErrandOutput(errandOutput{text: strings.Repeat("o\n", testBudget)}, errandOutput{text: "err\n"}, testBudget)
	if stderr != "err\n" {
		t.Fatal(stderr)
	}
	if n := encodedLen(t, stdout) + encodedLen(t, stderr); n > testBudget || n < testBudget-100 {
		t.Fatalf("total %d", n)
	}
}

func TestTailWithinCountsEscapesAndCutsAtALineStart(t *testing.T) {
	text := strings.Repeat("<a>\n", 1000)
	got := tailWithin(errandOutput{text: text}, 4000)
	if encodedLen(t, got) > 4000 {
		t.Fatalf("encoded %d", encodedLen(t, got))
	}
	marker, rest, _ := strings.Cut(got, "\n")
	if !strings.HasSuffix(text, rest) || !strings.HasPrefix(rest, "<a>\n") {
		t.Fatalf("tail %q", rest[:10])
	}
	if want := "[" + itoa(len(text)-len(rest)) + " bytes truncated]"; marker != want {
		t.Fatalf("marker %q, want %q", marker, want)
	}
}

func TestTailWithinAddsBytesAlreadyDropped(t *testing.T) {
	if got := tailWithin(errandOutput{text: "abc\n", dropped: 500}, 100); got != "[500 bytes truncated]\nabc\n" {
		t.Fatal(got)
	}
}

func TestTailWithinNeverSplitsARune(t *testing.T) {
	got := tailWithin(errandOutput{text: strings.Repeat("漢", 10000)}, 1000)
	_, rest, _ := strings.Cut(got, "\n")
	if !strings.HasPrefix(rest, "漢") || encodedLen(t, got) > 1000 {
		t.Fatalf("%q", rest[:6])
	}
}

func itoa(n int) string {
	b, _ := json.Marshal(n) //nolint:errcheck
	return string(b)
}

const natsReplyLimit = 1024 * 1024

func reply(t *testing.T, r ErrandResult) []byte {
	t.Helper()
	b, _, err := boshhandler.PerformHandlerWithJSON(
		[]byte(`{"method":"get_task","arguments":["t"],"reply_to":"r"}`),
		func(boshhandler.Request) boshhandler.Response { return boshhandler.NewValueResponse(r) },
		natsReplyLimit, boshlog.NewLogger(boshlog.LevelNone))
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func replyValue(t *testing.T, b []byte) ErrandResult {
	t.Helper()
	var v struct {
		Value ErrandResult `json:"value"`
	}
	if err := json.Unmarshal(b, &v); err != nil {
		t.Fatalf("%v: %.200s", err, b)
	}
	return v.Value
}

func TestErrandReplyKeepsEveryOutputThatFitsToday(t *testing.T) {
	base := len(reply(t, ErrandResult{ExitStatus: 1, Stderr: "err\n"}))
	out := strings.Repeat("x", natsReplyLimit-base)
	b := reply(t, ErrandResult{ExitStatus: 1, Stdout: out, Stderr: "err\n"})
	if r := replyValue(t, b); r.Stdout != out || r.Stderr != "err\n" || len(b) != natsReplyLimit {
		t.Fatalf("output that fits today changed; reply %d", len(b))
	}

	b = reply(t, ErrandResult{ExitStatus: 1, Stdout: out + "y", Stderr: "err\n"})
	r := replyValue(t, b)
	if !strings.HasPrefix(r.Stdout, "[") || !strings.HasSuffix(r.Stdout, "xy") || r.ExitStatus != 1 || len(b) > natsReplyLimit {
		t.Fatalf("one byte over: reply %d, stdout %.40q", len(b), r.Stdout)
	}
}

func TestFitWithinMarshalsWithinTheLimit(t *testing.T) {
	r := ErrandResult{ExitStatus: 2, Stdout: strings.Repeat("<o>\n", 300000), Stderr: strings.Repeat("\"e\"\n", 300000)}
	for _, limit := range []int{4096, 100 * 1024, natsReplyLimit} {
		b, err := json.Marshal(r.FitWithin(limit))
		if err != nil || len(b) > limit || len(b) < limit-errandResultLineSearch-errandResultMarkerReserve*2 {
			t.Fatalf("limit %d: marshaled %d, err %v", limit, len(b), err)
		}
	}
}
