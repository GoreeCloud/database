//go:build load

package api

import (
	"encoding/json"
	"fmt"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/GoreeCloud/identity/integrations/oidc/accesstoken"
)

// One person uploads many items for the first time, with the usual limits, while
// others read. It measures, and fails only on a wrong answer.
func TestUpload(t *testing.T) {
	const project = "api_upload"
	const items = 50_000
	f := start(t, project, func(c *Config) {
		p := c.Projects[project]
		p.Clients = map[string]accesstoken.CallerType{"notes-app": accesstoken.Person}
		c.Projects[project] = p
	})
	example, err := exampleSync(project)
	if err != nil {
		t.Fatal(err)
	}
	f.migrate(example)
	f.strict = true
	rows := "/v1/" + project + "/item"
	body := strings.Repeat("synthetic ", 40)
	one := func() map[string]any { return m{"id": operation(), "content": m{"text": body}} }
	reader := f.Token(t, "reader", nil)
	f.ask("POST", rows, reader, "", one())

	// How it was before: one request for each item, for ten seconds.
	writer := f.Token(t, "one-by-one", nil)
	begin, single := time.Now(), 0
	for time.Since(begin) < 10*time.Second {
		if status, _, _ := f.ask("POST", rows, writer, "", one()); status == 201 {
			single++
		} else {
			time.Sleep(50 * time.Millisecond)
		}
	}
	fmt.Printf("\none by one: %d items in 10 s\n", single)

	stop, waits := make(chan struct{}), make(chan []time.Duration)
	go func() {
		var all []time.Duration
		for {
			select {
			case <-stop:
				waits <- all
				return
			case <-time.After(time.Duration(80+rand.IntN(40)) * time.Millisecond):
				start := time.Now()
				if status, _, raw := f.ask("GET", rows+"?order=position&limit=50", reader, "", nil); status != 200 {
					t.Errorf("a reader was refused: %d %s", status, raw)
				}
				all = append(all, time.Since(start))
			}
		}
	}()
	begin = time.Now()
	var spent time.Duration
	held := 0
	for saved := 0; saved < items; {
		if time.Since(begin) > 280*time.Second*time.Duration(saved+1)/items+240*time.Second {
			t.Fatalf("too slow: %d in %s", saved, time.Since(begin))
		}
		// A sign-in lasts five minutes.
		if saved%10_000 == 0 {
			writer = f.Token(t, "uploader", nil)
		}
		list := make([]any, maxChanges)
		for i := range list {
			list[i] = m{"add": one()}
		}
		raw, _ := json.Marshal(list)
		for {
			start := time.Now()
			response, text := f.once(nil, "POST", rows, writer, string(raw))
			if response.StatusCode == 429 || response.StatusCode == 503 {
				held++
				time.Sleep(100 * time.Millisecond)
				continue
			}
			spent += time.Since(start)
			if response.StatusCode != 200 || strings.Count(text, `"status":201`) != maxChanges {
				t.Fatalf("%d %.300s", response.StatusCode, text)
			}
			break
		}
		saved += maxChanges
	}
	took := time.Since(begin)
	close(stop)
	all := <-waits
	slices.Sort(all)
	fmt.Printf("lists of %d: %d items in %.0f s, held back %d times, %.0f ms for one list\n", maxChanges, items, took.Seconds(), held, float64(spent.Milliseconds())/float64(items/maxChanges))
	fmt.Printf("another person's list of 50 meanwhile, %d times: half within %.1f ms, 95%% within %.1f ms, all within %.1f ms\n", len(all), ms(all[len(all)/2]), ms(all[len(all)*95/100]), ms(all[len(all)-1]))
	if got := f.items(rows+"?order=position.desc&limit=1", writer); len(got) != 1 || got[0].Position != items {
		t.Fatalf("the last number: %+v", got)
	}
}

func ms(d time.Duration) float64 { return float64(d.Microseconds()) / 1000 }
