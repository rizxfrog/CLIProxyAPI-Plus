package helps

import (
	"net/http"
	"strings"
	"testing"
	"time"
)

func TestDevEcoConversationIDs(t *testing.T) {
	const beginning = `{"messages":[{"role":"system","content":"context"},{"role":"user","content":[{"type":"text", "text":"find"}]}`
	const tool = `,{"role":"assistant","tool_calls":[{"id":"t"}]},{"role":"tool","tool_call_id":"t","content":"found"}`
	first := []byte(beginning + `]}`)
	session, task := devEcoIDs(nil, first, "first-account")
	if !strings.HasPrefix(session, "ses_") || !strings.HasPrefix(task, "msg_") {
		t.Fatal("DevEco IDs need their wire prefixes")
	}
	compact := strings.ReplaceAll(beginning, ", ", ",")
	followSession, followTask := devEcoIDs(nil, []byte(compact+tool+`]}`), "first-account")
	if followSession != session || followTask != task {
		t.Fatalf("tool result opened a new session or task: %s %s -> %s %s", session, task, followSession, followTask)
	}
	nextSession, nextTask := devEcoIDs(nil, []byte(compact+tool+`,{"role":"user","content":"next"}]}`), "first-account")
	if nextSession != session || nextTask == task {
		t.Fatal("next user message must change only the task")
	}
	if otherSession, _ := devEcoIDs(nil, first, "second-account"); otherSession == session {
		t.Fatal("anonymous openings crossed accounts")
	}
	if otherSession, _ := devEcoIDs(nil, []byte(strings.Replace(string(first), "find", "other", 1)), "first-account"); otherSession == session {
		t.Fatal("different opening reused a session")
	}
	named := http.Header{"X-Deveco-Session": {session}, "X-Session-Id": {"lower-priority"}}
	if got, _ := devEcoIDs(named, first, "second-account"); got != session {
		t.Fatal("caller-supplied native session was not preserved")
	}
	named = http.Header{"X-Session-Id": {strings.Repeat("x", 60)}}
	left, _ := devEcoIDs(named, first, "first-account")
	right, _ := devEcoIDs(named, []byte(`{"messages":[]}`), "first-account")
	if left != right || len(left) != 30 || left == session {
		t.Fatal("caller-provided affinity must produce a stable bounded ID")
	}
}

func TestDevEcoAdjacentStreamFrames(t *testing.T) {
	const first = `{"choices":[{"delta":{"content":"one"}}]}`
	const refusal = `{"error":{"code":"403","type":"UserSessionLimitExceeded"}}`
	source := strings.NewReader("data: " + first + "\ndata: " + refusal + "\ndata: [DONE]\n")
	var frames []string
	err := ReadDevEcoStream(t.Context(), source, func(_ string, data []byte) error {
		frames = append(frames, string(data))
		return nil
	})
	if err != nil || len(frames) != 3 || frames[0] != first || frames[1] != refusal || frames[2] != "[DONE]" {
		t.Fatalf("adjacent refusals lost in an answer: %v, %v", frames, err)
	}
}

func TestDevEcoGeneratedSuspensionWordsAreNotARefusal(t *testing.T) {
	for _, field := range []string{"delta", "message"} {
		body := []byte(`{"choices":[{"` + field + `":{"content":"Your account has been temporarily suspended."}}]}`)
		if err := DevEcoRefusal(200, body, time.Unix(1, 0)); err != nil {
			t.Fatalf("treated generated %s as a suspension: %+v", field, err)
		}
	}
}
