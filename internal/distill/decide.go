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
//     a second, faster model can give these verdicts (decide.fast), and shortlist the memories
//     below for the first;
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

// FastDecider calls the fast model of an endpoint; nil when the settings name none.
func FastDecider(e Endpoint) Decider {
	if e.Fast == nil {
		return nil
	}
	return HTTPDecider(e.ForFast())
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

var contradictQuestion = Question{
	Type:         "choice",
	Instructions: "The state holds a remembered fact about a software project, a line from a later session that looked like a contradiction, and the other user/tool lines of that turn. Does the turn genuinely prove that the remembered fact is now wrong or obsolete?",
	Criteria: map[string]string{
		contradicts: "The turn proves the fact has permanently changed or is false: a different host, path, tool, database or config has replaced what the fact states, or the thing was genuinely removed.",
		unrelated:   "The turn does NOT prove the fact is gone: stopping or restarting a container/service, using one alternative among several, a one-off override for a single test, checking a different path, or a transient action.",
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

// judgeContradiction double-checks a suspected contradiction with the surrounding non-assistant
// lines of the turn so transient actions (restarts, temporary overrides) do not kill valid facts.
func judgeContradiction(ctx context.Context, decide Decider, m Memory, line, turnCtx string) (float64, error) {
	answers, err := decide(ctx, map[string]string{"remembered_fact": fact(m), "later_line": line, "turn_context": turnCtx}, map[string]Question{"verdict": contradictQuestion})
	if err != nil {
		return 0, err
	}
	return answers["verdict"].Probabilities[contradicts], nil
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
	// shortlist is how many memories the fast model leaves for the decision model to choose
	// from. On real stores the memory that says the same was the fast model's first choice in
	// 15 of 16 cases; eight leave room for the one it ranks lower.
	shortlist = 8
)

// sameAmong asks which of the listed memories states what m states: the probability for each,
// by its index in others. A question lists up to sameOptions memories by name and description,
// and "none".
func sameAmong(ctx context.Context, decide Decider, m Memory, others []Memory, list []int) (map[int]float64, error) {
	out := map[int]float64{}
	for start := 0; start < len(list); start += sameOptions {
		criteria := map[string]string{noneOption: "No listed memory states this fact."}
		index := map[string]int{}
		for _, i := range list[start:min(start+sameOptions, len(list))] {
			k := others[i]
			key := k.Name
			for n := 2; criteria[key] != ""; n++ { // the same name in two projects
				key = fmt.Sprintf("%s#%d", k.Name, n)
			}
			criteria[key] = k.Description
			index[key] = i
		}
		q := Question{Type: "choice", Criteria: criteria,
			Instructions: "The state is a new note. Which listed memory states the same fact as the note? Choose none when no listed memory states that fact, even if some share its subject."}
		answers, err := decide(ctx, map[string]string{"new_note": fact(m)}, map[string]Question{"same": q})
		if err != nil {
			return nil, err
		}
		for key, p := range answers["same"].Probabilities {
			if i, ok := index[key]; ok {
				out[i] = p
			}
		}
	}
	return out, nil
}

// sameAs looks among others for the memory that states what m states. It returns its index and
// the probability, or -1.
//
// The decision model reads every listed memory for its answer, so a store of some hundred
// memories costs it minutes for each new one. With a fast model (decide.fast) that one reads the
// whole list first. When it gives no memory a probability of floor or more, none says the same,
// which is the case for most new memories, and the decision model is not asked; otherwise the
// decision model chooses among the few the fast one ranks highest. That two memories say the
// same is always the decision model's verdict; a duplicate the fast one overlooks stays a
// duplicate in the store, and no memory is lost for it. A fast model that fails is done without.
func sameAs(ctx context.Context, decide, fast Decider, floor float64, m Memory, others []Memory) (int, float64, error) {
	list := make([]int, len(others))
	for i := range list {
		list[i] = i
	}
	if fast != nil {
		if probs, err := sameAmong(ctx, fast, m, others, list); err == nil {
			sort.SliceStable(list, func(a, b int) bool { return probs[list[a]] > probs[list[b]] })
			if len(list) > 0 && probs[list[0]] < floor {
				return -1, 0, nil
			}
			list = list[:min(shortlist, len(list))]
			sort.Ints(list) // in scope first, as the caller ordered them
		} else if ctx.Err() != nil {
			return -1, 0, ctx.Err()
		}
	}
	probs, err := sameAmong(ctx, decide, m, others, list)
	if err != nil {
		return -1, 0, err
	}
	best, bestP := -1, 0.0
	for _, i := range list {
		if probs[i] > bestP {
			best, bestP = i, probs[i]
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
func findTwin(ctx context.Context, decide, fast Decider, floor float64, m Memory, known []Memory, threshold float64, now time.Time) (twin, bool, error) {
	var others []Memory
	for _, k := range known {
		if k.ID == m.ID || (k.Unreviewed() && k.Expired(now)) || (k.Disputed != "" && !k.Reviewed) {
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
	i, p, err := sameAs(ctx, decide, fast, floor, m, others)
	if err != nil || i < 0 {
		return twin{}, false, err
	}
	k := others[i]
	return twin{old: k, p: p, same: p >= threshold, promote: k.Project != m.Project && k.Project != ""}, true, nil
}

const relevanceBatch = 16

// relevantAmong asks which of the listed memories matter most for a task, forty at a time, using
// a choice question so a fast model can shortlist a large store in seconds instead of running
// hundreds of noul questions on the main model.
func relevantAmong(ctx context.Context, decide Decider, task string, ms []Memory, list []int) (map[int]float64, error) {
	out := map[int]float64{}
	state := map[string]string{"task": util.Truncate(task, 2000)}
	for start := 0; start < len(list); start += sameOptions {
		criteria := map[string]string{noneOption: "No listed note matters for this task."}
		index := map[string]int{}
		for _, i := range list[start:min(start+sameOptions, len(list))] {
			k := ms[i]
			key := k.Name
			for n := 2; criteria[key] != ""; n++ {
				key = fmt.Sprintf("%s#%d", k.Name, n)
			}
			criteria[key] = k.Description
			index[key] = i
		}
		q := Question{Type: "choice", Criteria: criteria,
			Instructions: "The state is a task an assistant is about to do. Which listed note matters most for doing this task or avoiding a mistake? Choose none if no listed note matters."}
		answers, err := decide(ctx, state, map[string]Question{"pick": q})
		if err != nil {
			return nil, err
		}
		for key, p := range answers["pick"].Probabilities {
			if i, ok := index[key]; ok {
				out[i] = p
			}
		}
	}
	return out, nil
}

// shortlistForTask reduces list to at most limit indices using choice questions on fast (falling
// back to decide on error). When list already fits, no model call is made.
func shortlistForTask(ctx context.Context, decide, fast Decider, task string, ms []Memory, list []int, limit int) ([]int, error) {
	if len(list) <= limit {
		return list, nil
	}
	var probs map[int]float64
	var err error
	if fast != nil {
		if probs, err = relevantAmong(ctx, fast, task, ms, list); err != nil && ctx.Err() != nil {
			return nil, ctx.Err()
		}
	}
	if probs == nil {
		if decide == nil {
			return nil, err
		}
		if probs, err = relevantAmong(ctx, decide, task, ms, list); err != nil {
			return nil, err
		}
	}
	picked := append([]int(nil), list...)
	sort.SliceStable(picked, func(a, b int) bool { return probs[picked[a]] > probs[picked[b]] })
	return picked[:limit], nil
}

// scoreNoul asks, for each memory named by indices, how likely it matters for a task.
func scoreNoul(ctx context.Context, decide Decider, task string, ms []Memory, indices []int) (map[int]float64, error) {
	out := map[int]float64{}
	state := map[string]string{"task": util.Truncate(task, 2000)}
	for start := 0; start < len(indices); start += relevanceBatch {
		questions := map[string]Question{}
		for _, i := range indices[start:min(start+relevanceBatch, len(indices))] {
			questions[fmt.Sprintf("m%d", i)] = Question{Type: "noul",
				Instructions: "Would an assistant about to do the task in the state do it differently, or avoid a mistake, by knowing this note? Note: " + fact(ms[i])}
		}
		answers, err := decide(ctx, state, questions)
		if err != nil {
			return nil, err
		}
		for key, a := range answers {
			var i int
			if _, err := fmt.Sscanf(key, "m%d", &i); err == nil && i >= 0 && i < len(ms) {
				out[i] = a.Noul
			}
		}
	}
	return out, nil
}

// relevance asks, for each memory, how likely it matters for a task. When there are more facts
// than one noul batch holds, a choice pass shortlists project and global memories separately so
// neither crowds out the other, and only the shortlist is scored with noul. Fast is preferred when
// configured and falls back to decide on error.
func relevance(ctx context.Context, decide, fast Decider, task string, ms []Memory) ([]float64, error) {
	out := make([]float64, len(ms))
	if len(ms) == 0 {
		return out, nil
	}
	var indices []int
	if len(ms) <= relevanceBatch {
		indices = make([]int, len(ms))
		for i := range indices {
			indices[i] = i
		}
	} else {
		var proj, glob []int
		for i, m := range ms {
			if m.Project != "" {
				proj = append(proj, i)
			} else {
				glob = append(glob, i)
			}
		}
		projCap, globCap := splitCap(relevanceBatch, len(proj), len(glob), relevanceBatch/2)
		pPick, err := shortlistForTask(ctx, decide, fast, task, ms, proj, projCap)
		if err != nil {
			return nil, err
		}
		gPick, err := shortlistForTask(ctx, decide, fast, task, ms, glob, globCap)
		if err != nil {
			return nil, err
		}
		indices = append(pPick, gPick...)
	}
	var scores map[int]float64
	var err error
	if fast != nil {
		if scores, err = scoreNoul(ctx, fast, task, ms, indices); err != nil && ctx.Err() != nil {
			return nil, ctx.Err()
		}
	}
	if scores == nil {
		if decide == nil {
			return nil, err
		}
		if scores, err = scoreNoul(ctx, decide, task, ms, indices); err != nil {
			return nil, err
		}
	}
	for i, p := range scores {
		out[i] = p
	}
	return out, nil
}
