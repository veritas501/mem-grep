package distill

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/veritas501/mem-grep/internal/util"
)

// The decision model: a classifier served over HTTP (POST /v1/systemone, the request
// shape of Jev, pplx-decider, Clef and their servers). It reads a state and typed questions and
// returns a probability for every allowed answer; it writes no text. A pass asks it what a program
// cannot decide and a chat model answers without a number to hold it to:
//
//   - does a line of a later session confirm or contradict a memory on probation (verify.go);
//   - does a new memory state what one in the store already states (a pass merges such
//     memories; what the user said in two projects becomes global);
//   - does a fact the user stated hold on the whole machine or in one project;
//   - which memories matter for the task a session is about to do (mg mem recall --task).
//
// Every answer counts only from decide.threshold on. Without [decide] in the settings a pass does
// none of this; a model that cannot be reached is logged and skipped, never a reason to lose a
// memory.

// Question is one typed question about a state.
type Question struct {
	// Type is "choice" (Criteria: option → what it means) or "noul" (yes or no; no criteria).
	Type         string            `json:"type"`
	Instructions string            `json:"instructions,omitempty"`
	Criteria     map[string]string `json:"criteria,omitempty"`
}

// Answer is the model's answer to one question.
type Answer struct {
	// Choice and Probabilities answer a choice question.
	Choice        string             `json:"choice"`
	Probabilities map[string]float64 `json:"probabilities"`
	// Noul answers a noul question: the probability of yes.
	Noul float64 `json:"noul"`
}

// Decider answers questions about a state: one answer for each question, by its key.
type Decider func(ctx context.Context, state any, questions map[string]Question) (map[string]Answer, error)

// RetryWait is how long a failed request waits before its second try; the third waits twice as
// long.
var RetryWait = 2 * time.Second

// HTTPDecider calls a decision endpoint; nil when none is configured.
func HTTPDecider(e Endpoint) Decider {
	if !e.Configured() {
		return nil
	}
	// A request that gets no answer is given up after decide.timeout and tried again, so that a
	// connection that went dead does not hold a pass for ever. Three tries must stay well under
	// the half hour after which a lock nobody refreshed is taken over (lock.go).
	client := &http.Client{Timeout: time.Duration(e.Timeout)}
	return func(ctx context.Context, state any, questions map[string]Question) (map[string]Answer, error) {
		request := map[string]any{"state": state, "questions": questions}
		if e.Model != "" {
			request["model"] = e.Model
		}
		body, err := json.Marshal(request)
		if err != nil {
			return nil, err
		}
		var answer struct {
			Answers map[string]Answer `json:"answers"`
		}
		// a connection that drops or a server that is restarting is tried again; a refusal is not
		for attempt := 1; ; attempt++ {
			retry, err := post(ctx, client, e, body, &answer)
			if err == nil {
				break
			}
			if !retry || attempt == 3 || ctx.Err() != nil {
				return nil, err
			}
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(time.Duration(attempt) * RetryWait):
			}
		}
		for key := range questions {
			if _, ok := answer.Answers[key]; !ok {
				return nil, fmt.Errorf("%s: no answer to question %q", e.URL, key)
			}
		}
		return answer.Answers, nil
	}
}

// post sends one request; retry says whether a failure may pass (no connection, a 5xx status).
func post(ctx context.Context, client *http.Client, e Endpoint, body []byte, answer any) (retry bool, err error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, e.URL, bytes.NewReader(body))
	if err != nil {
		return false, err
	}
	req.Header.Set("Content-Type", "application/json")
	if key := e.Key(); key != "" {
		req.Header.Set("Authorization", "Bearer "+key)
	}
	resp, err := client.Do(req)
	if err != nil {
		return true, err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
	if err != nil {
		return true, err
	}
	if resp.StatusCode/100 != 2 {
		return resp.StatusCode >= 500, fmt.Errorf("%s: %s: %s", e.URL, resp.Status, util.Truncate(string(data), 200))
	}
	return false, json.Unmarshal(data, answer)
}

// fact is what a memory states, without the reasons and advice that follow it in the body.
func fact(m Memory) string {
	body := m.Body
	if i := strings.Index(body, "**Why:**"); i >= 0 {
		body = body[:i]
	}
	return util.Truncate(strings.TrimSpace(m.Description+"\n"+strings.TrimSpace(body)), 900)
}

// The verdicts on a memory (verify.go).
const (
	confirms    = "confirms"
	contradicts = "contradicts"
	unrelated   = "unrelated"
)

var verdictQuestion = Question{
	Type:         "choice",
	Instructions: "The state holds a remembered fact about a software project and one line from a later terminal session. What does the line show about the fact?",
	Criteria: map[string]string{
		confirms:    "The line shows the fact still holds: the same value, path, command or name, in use and working.",
		contradicts: "The line shows the fact no longer holds: a different value in the same place, or the thing removed or replaced.",
		unrelated:   "The line only shares words with the fact, is about something else, or does not settle it.",
	},
}

// judge asks what one line of a later session shows about a memory.
func judge(ctx context.Context, decide Decider, m Memory, line string) (map[string]float64, error) {
	answers, err := decide(ctx, map[string]string{"remembered_fact": fact(m), "later_line": line}, map[string]Question{"verdict": verdictQuestion})
	if err != nil {
		return nil, err
	}
	return answers["verdict"].Probabilities, nil
}

const everywhereOption = "everywhere"

var scopeQuestion = Question{
	Type:         "choice",
	Instructions: "The state is a note an assistant keeps about a user's work, with the directory it was learnt in. Where does the note apply?",
	Criteria: map[string]string{
		everywhereOption: "It holds in any directory on this machine: about the user, their habits and language, the operating system, installed tools, the network or how to reach a host.",
		"this_project":   "It is about one project, repository, piece of work or its files, and would be wrong or useless in another project.",
	},
}

// everywhere asks how likely a memory holds on the whole machine and not in one project only.
func everywhere(ctx context.Context, decide Decider, m Memory, cwd string) (float64, error) {
	answers, err := decide(ctx, map[string]string{"note": fact(m), "learnt_in": cwd}, map[string]Question{"scope": scopeQuestion})
	if err != nil {
		return 0, err
	}
	return answers["scope"].Probabilities[everywhereOption], nil
}

const (
	noneOption = "none"
	// sameOptions bounds the memories one question lists: the model reads all of them for every
	// answer, and a longer list is slower than two shorter ones.
	sameOptions = 40
)

// sameAs looks among others for the memory that states what m states. It returns its index and
// the probability, or -1. Each question lists some of the memories by name and description, and
// "none".
func sameAs(ctx context.Context, decide Decider, m Memory, others []Memory) (int, float64, error) {
	best, bestP := -1, 0.0
	for start := 0; start < len(others); start += sameOptions {
		part := others[start:min(start+sameOptions, len(others))]
		criteria := map[string]string{noneOption: "No listed memory states this fact."}
		index := map[string]int{}
		for i, k := range part {
			key := k.Name
			for n := 2; criteria[key] != ""; n++ { // the same name in two projects
				key = fmt.Sprintf("%s#%d", k.Name, n)
			}
			criteria[key] = k.Description
			index[key] = start + i
		}
		q := Question{Type: "choice", Criteria: criteria,
			Instructions: "The state is a new note. Which listed memory states the same fact as the note? Choose none when no listed memory states that fact, even if some share its subject."}
		answers, err := decide(ctx, map[string]string{"new_note": fact(m)}, map[string]Question{"same": q})
		if err != nil {
			return -1, 0, err
		}
		for key, p := range answers["same"].Probabilities {
			if i, ok := index[key]; ok && p > bestP {
				best, bestP = i, p
			}
		}
	}
	return best, bestP, nil
}

// twin is the known memory nearest to a new one.
type twin struct {
	old Memory
	// same: the probability reaches the threshold, the two say the same.
	same bool
	// promote: the user said the same in another project, so the memory belongs to every project.
	promote bool
	p       float64
}

// habit reports whether a memory is the user's own word about themselves or their way of working.
func habit(m Memory) bool { return (m.Type == "user" || m.Type == "feedback") && trusted(m) }

// findTwin looks among the store's memories for the one nearest to what m says; found is false
// when there is none to compare with. In m's own project
// or among the global ones that is a duplicate; in another project it counts only when both are
// the user's habits, and then promotes. A memory of the same id is not a twin: merge handles it.
func findTwin(ctx context.Context, decide Decider, m Memory, known []Memory, threshold float64, now time.Time) (twin, bool, error) {
	var others []Memory
	for _, k := range known {
		if k.ID == m.ID || (k.Unreviewed() && k.Expired(now)) {
			continue
		}
		if k.Project != m.Project && k.Project != "" && (m.Project == "" || !habit(k) || !habit(m)) {
			continue // similar facts of different projects are different facts
		}
		others = append(others, k)
	}
	if len(others) == 0 {
		return twin{}, false, nil
	}
	// in scope first: when a list is cut into several questions, a duplicate beats a promotion
	inScope := func(k Memory) bool { return k.Project == m.Project || k.Project == "" }
	sort.SliceStable(others, func(i, j int) bool { return inScope(others[i]) && !inScope(others[j]) })
	i, p, err := sameAs(ctx, decide, m, others)
	if err != nil || i < 0 {
		return twin{}, false, err
	}
	k := others[i]
	return twin{old: k, p: p, same: p >= threshold, promote: k.Project != m.Project && k.Project != ""}, true, nil
}

// relevance asks, for each memory, how likely it matters for a task.
func relevance(ctx context.Context, decide Decider, task string, ms []Memory) ([]float64, error) {
	out := make([]float64, len(ms))
	// one request for a handful of memories: the server runs their questions together
	const batch = 16
	for start := 0; start < len(ms); start += batch {
		questions := map[string]Question{}
		for i := start; i < min(start+batch, len(ms)); i++ {
			questions[fmt.Sprintf("m%d", i)] = Question{Type: "noul",
				Instructions: "Would an assistant about to do the task in the state do it differently, or avoid a mistake, by knowing this note? Note: " + fact(ms[i])}
		}
		answers, err := decide(ctx, map[string]string{"task": util.Truncate(task, 2000)}, questions)
		if err != nil {
			return nil, err
		}
		for key, a := range answers {
			var i int
			if _, err := fmt.Sscanf(key, "m%d", &i); err == nil && i >= 0 && i < len(out) {
				out[i] = a.Noul
			}
		}
	}
	return out, nil
}
