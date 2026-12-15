package distill

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
)

// answering returns a decider that gives the options of a same-fact question the probabilities
// of favour (the rest goes to "none"), and notes how many options each question listed.
func answering(favour map[string]float64, asked *[]int) Decider {
	return func(_ context.Context, _ any, questions map[string]Question) (map[string]Answer, error) {
		q := questions["same"]
		*asked = append(*asked, len(q.Criteria)-1)
		probs := map[string]float64{}
		for option := range q.Criteria {
			probs[option] = favour[option]
		}
		return map[string]Answer{"same": {Probabilities: probs}}, nil
	}
}

// The fast model reads the whole store; the decision model chooses among the few it ranks highest.
func TestShortlist(t *testing.T) {
	ctx := context.Background()
	m := Memory{Name: "new", Description: "the new note"}
	var others []Memory
	for i := 0; i < 100; i++ {
		others = append(others, Memory{Name: fmt.Sprintf("m%d", i), Description: fmt.Sprintf("fact %d", i)})
	}

	// without a fast model the decision model reads everything, forty memories a question
	var big []int
	i, p, err := sameAs(ctx, answering(map[string]float64{"m77": 0.95}, &big), nil, 0.2, m, others)
	if err != nil || i != 77 || p != 0.95 || fmt.Sprint(big) != "[40 40 20]" {
		t.Fatalf("no fast model: %d %.2f %v, asked %v", i, p, err, big)
	}

	// with one, it is asked once, about the shortlist; the verdict and its probability are its own
	var fast []int
	big = nil
	i, p, err = sameAs(ctx, answering(map[string]float64{"m77": 0.95}, &big), answering(map[string]float64{"m77": 0.4, "m3": 0.5, "m90": 0.1}, &fast), 0.2, m, others)
	if err != nil || i != 77 || p != 0.95 || fmt.Sprint(fast) != "[40 40 20]" || fmt.Sprint(big) != fmt.Sprint([]int{shortlist}) {
		t.Fatalf("fast model: %d %.2f %v, fast asked %v, decision model asked %v", i, p, err, fast, big)
	}

	// what the fast model does not rank high enough is not found: a duplicate stays, nothing is lost
	big = nil
	if i, _, err = sameAs(ctx, answering(map[string]float64{"m77": 0.95}, &big), answering(map[string]float64{"m1": 0.1, "m2": 0.1, "m3": 0.1, "m4": 0.1, "m5": 0.1, "m6": 0.1, "m7": 0.3, "m8": 0.1}, &fast), 0.2, m, others); err != nil || i != -1 || len(big) != 1 {
		t.Fatalf("overlooked by the fast model: %d %v", i, err)
	}

	// a fast model that fails is done without
	big = nil
	failing := func(context.Context, any, map[string]Question) (map[string]Answer, error) {
		return nil, errors.New("down")
	}
	if i, _, err = sameAs(ctx, answering(map[string]float64{"m77": 0.95}, &big), failing, 0.2, m, others); err != nil || i != 77 || len(big) != 3 {
		t.Fatalf("fast model down: %d %v, asked %v", i, err, big)
	}

	// when the fast model finds nothing near, none says the same: the decision model is not asked
	fast, big = nil, nil
	if i, _, err = sameAs(ctx, answering(map[string]float64{"m77": 0.95}, &big), answering(map[string]float64{"m77": 0.19, "m3": 0.1}, &fast), 0.2, m, others); err != nil || i != -1 || len(big) != 0 || len(fast) != 3 {
		t.Fatalf("nothing near: %d %v, fast asked %v, decision model asked %v", i, err, fast, big)
	}
	// … unless the floor is 0
	if i, _, err = sameAs(ctx, answering(map[string]float64{"m77": 0.95}, &big), answering(map[string]float64{"m77": 0.19}, &fast), 0, m, others); err != nil || i != 77 {
		t.Fatalf("floor 0: %d %v", i, err)
	}
	// … also in a store no larger than the shortlist
	fast, big = nil, nil
	if i, _, err = sameAs(ctx, answering(map[string]float64{"m5": 0.95}, &big), answering(nil, &fast), 0.2, m, others[:shortlist]); err != nil || i != -1 || len(fast) != 1 || len(big) != 0 {
		t.Fatalf("small store: %d %v, fast asked %v, decision model asked %v", i, err, fast, big)
	}
}

// Large stores are shortlisted separately for project and global facts before noul scoring, and
// the fast model handles both stages when configured (falling back to decide on error).
func TestRelevanceShortlist(t *testing.T) {
	ctx := context.Background()
	var ms []Memory
	for i := 0; i < 20; i++ {
		ms = append(ms, Memory{Name: fmt.Sprintf("p%d", i), Project: "/proj", Description: fmt.Sprintf("project fact %d", i)})
	}
	for i := 0; i < 50; i++ {
		ms = append(ms, Memory{Name: fmt.Sprintf("g%d", i), Description: fmt.Sprintf("global fact %d", i)})
	}
	recorder := func(favourChoice map[string]float64, favourNoul map[string]float64, choiceSizes, noulSizes *[]int) Decider {
		return func(_ context.Context, _ any, questions map[string]Question) (map[string]Answer, error) {
			if q, ok := questions["pick"]; ok {
				*choiceSizes = append(*choiceSizes, len(q.Criteria)-1)
				probs := map[string]float64{}
				for opt := range q.Criteria {
					probs[opt] = favourChoice[opt]
				}
				return map[string]Answer{"pick": {Probabilities: probs}}, nil
			}
			*noulSizes = append(*noulSizes, len(questions))
			ans := map[string]Answer{}
			for k, q := range questions {
				p := 0.05
				for substr, score := range favourNoul {
					if len(substr) > 0 && strings.Contains(q.Instructions, substr) {
						p = score
					}
				}
				ans[k] = Answer{Noul: p}
			}
			return ans, nil
		}
	}

	// small store (<= 16): skips choice completely, scores directly with noul on fast
	var fc, fn, dc, dn []int
	fast := recorder(nil, map[string]float64{"project fact 3": 0.9}, &fc, &fn)
	dec := recorder(nil, nil, &dc, &dn)
	probs, err := relevance(ctx, dec, fast, "task", ms[:10])
	if err != nil || probs[3] != 0.9 || len(fc) != 0 || fmt.Sprint(fn) != "[10]" || len(dc)+len(dn) != 0 {
		t.Fatalf("small store: err=%v p3=%.2f fc=%v fn=%v dc=%v dn=%v", err, probs[3], fc, fn, dc, dn)
	}

	// large store (20 project + 50 global): choice shortlists 8 project + 8 global, then 1 noul batch of 16
	fc, fn, dc, dn = nil, nil, nil, nil
	fast = recorder(map[string]float64{"p17": 0.9, "g42": 0.8}, map[string]float64{"project fact 17": 0.92, "global fact 42": 0.81}, &fc, &fn)
	probs, err = relevance(ctx, dec, fast, "task", ms)
	if err != nil || probs[17] != 0.92 || probs[20+42] != 0.81 || fmt.Sprint(fc) != "[20 40 10]" || fmt.Sprint(fn) != "[16]" || len(dc)+len(dn) != 0 {
		t.Fatalf("large store: err=%v p17=%.2f g42=%.2f fc=%v fn=%v dc=%v dn=%v", err, probs[17], probs[62], fc, fn, dc, dn)
	}

	// fast model failure falls back to decide
	dc, dn = nil, nil
	failing := func(context.Context, any, map[string]Question) (map[string]Answer, error) {
		return nil, errors.New("down")
	}
	dec = recorder(map[string]float64{"p17": 0.9}, map[string]float64{"project fact 17": 0.88}, &dc, &dn)
	probs, err = relevance(ctx, dec, failing, "task", ms)
	if err != nil || probs[17] != 0.88 || fmt.Sprint(dc) != "[20 40 10]" || fmt.Sprint(dn) != "[16]" {
		t.Fatalf("fallback: err=%v p17=%.2f dc=%v dn=%v", err, probs[17], dc, dn)
	}
}
