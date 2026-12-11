package jobs

import (
	"encoding/json"
	"os"
	"testing"
	"time"
)

// houndGolden is testdata/hound_golden.json: what hound's own TypeScript
// computes, for the two functions where the port has to agree exactly. A job
// id that differed would make the same emit two jobs when a Go and a Deno
// process share a Redis; a cron that fired a second apart would run twice.
type houndGolden struct {
	IDs []struct {
		Event   string  `json:"event"`
		Payload *string `json:"payload"` // JSON text; nil when the payload was undefined
		ID      string  `json:"id"`
	} `json:"ids"`
	Crons []struct {
		Pattern string `json:"pattern"`
		Start   int64  `json:"start"`
		Next    int64  `json:"next"`
	} `json:"crons"`
	Invalid []struct {
		Pattern string `json:"pattern"`
		OK      bool   `json:"ok"`
	} `json:"invalid"`
}

func loadGolden(t *testing.T) houndGolden {
	t.Helper()
	raw, err := os.ReadFile("testdata/hound_golden.json")
	if err != nil {
		t.Fatal(err)
	}
	var g houndGolden
	if err := json.Unmarshal(raw, &g); err != nil {
		t.Fatal(err)
	}
	if len(g.IDs) == 0 || len(g.Crons) == 0 || len(g.Invalid) == 0 {
		t.Fatal("testdata/hound_golden.json is empty")
	}
	return g
}

func TestParityJobID(t *testing.T) {
	t.Parallel()
	for _, c := range loadGolden(t).IDs {
		var payload any
		text := "undefined"
		if c.Payload != nil {
			payload, text = json.RawMessage(*c.Payload), *c.Payload
		}
		if got := JobID(c.Event, payload); got != c.ID {
			t.Errorf("JobID(%q, %s) = %s, hound computes %s", c.Event, text, got, c.ID)
		}
	}
}

// The same payload reaches JobID as a Go value far more often than as JSON
// text. Whatever shape it arrives in, it is one job.
func TestParityJobIDIsShapeIndependent(t *testing.T) {
	t.Parallel()
	type inner struct {
		Z []int `json:"z"`
		A bool  `json:"a"`
	}
	type payload struct {
		Name  string `json:"name"`
		Count int    `json:"count"`
		In    inner  `json:"in"`
	}
	want := JobID("e", json.RawMessage(`{"count":3,"in":{"a":true,"z":[1,2]},"name":"<wolf> & co"}`))
	for name, v := range map[string]any{
		"struct":         payload{Name: "<wolf> & co", Count: 3, In: inner{Z: []int{1, 2}, A: true}},
		"pointer":        &payload{Name: "<wolf> & co", Count: 3, In: inner{Z: []int{1, 2}, A: true}},
		"map":            map[string]any{"name": "<wolf> & co", "in": map[string]any{"z": []int{1, 2}, "a": true}, "count": 3},
		"unordered JSON": json.RawMessage(`{ "name": "<wolf> & co", "in": {"z":[1,2], "a":true}, "count": 3 }`),
	} {
		if got := JobID("e", v); got != want {
			t.Errorf("%s: %s, want %s", name, got, want)
		}
	}
}

func TestParityCronNext(t *testing.T) {
	t.Parallel()
	for _, c := range loadGolden(t).Crons {
		cron, err := ParseCron(c.Pattern)
		if err != nil {
			t.Errorf("ParseCron(%q): %v — hound accepts it", c.Pattern, err)
			continue
		}
		start := time.UnixMilli(c.Start).UTC()
		if got := cron.Next(start).UnixMilli(); got != c.Next {
			t.Errorf("%q after %s: %s, hound computes %s", c.Pattern, start.Format(time.RFC3339Nano),
				time.UnixMilli(got).UTC().Format(time.RFC3339Nano), time.UnixMilli(c.Next).UTC().Format(time.RFC3339Nano))
		}
	}
}

func TestParityCronRejectsWhatHoundRejects(t *testing.T) {
	t.Parallel()
	for _, c := range loadGolden(t).Invalid {
		_, err := ParseCron(c.Pattern)
		if (err == nil) != c.OK {
			t.Errorf("ParseCron(%q): err = %v, hound accepts = %v", c.Pattern, err, c.OK)
		}
	}
}

// A cron fires in the zone of the time it is asked about: "0 9 * * *" on a
// server in Sydney is nine in Sydney. Hound gets this from Date's local
// getters; here it is the time's own Location.
func TestCronNextUsesTheTimesOwnZone(t *testing.T) {
	t.Parallel()
	loc, err := time.LoadLocation("Australia/Sydney")
	if err != nil {
		t.Skip("no zone database:", err)
	}
	cron, err := ParseCron("0 9 * * *")
	if err != nil {
		t.Fatal(err)
	}
	next := cron.Next(time.Date(2026, 12, 12, 10, 0, 0, 0, loc))
	if want := time.Date(2026, 12, 13, 9, 0, 0, 0, loc); !next.Equal(want) {
		t.Fatalf("next = %s, want %s", next, want)
	}
}
