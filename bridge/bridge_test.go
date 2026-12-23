// SPDX-License-Identifier: Apache-2.0
package main

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/alibaba/open-code-review/internal/config/template"
	"github.com/alibaba/open-code-review/internal/llm"
	"github.com/alibaba/open-code-review/internal/tool"
)

// A request goes out as a prompt, `bridge next` claims it once, and the subagent's
// answer comes back as OCR's ChatResponse.
func TestBridgeRoundTrip(t *testing.T) {
	dir := t.TempDir()
	c, err := newBridgeClient(dir)
	if err != nil {
		t.Fatal(err)
	}
	ctx := llm.WithRequestMeta(context.Background(), llm.RequestMeta{Model: "opus", TaskType: "review_filter_task", FilePath: "a.go", RequestNo: 1})
	tools := []llm.ToolDef{{Type: "function", Function: llm.FunctionDef{Name: "approve_all_comments"}}}
	done := make(chan *llm.ChatResponse, 1)
	go func() {
		resp, err := c.CompletionsWithCtx(ctx, llm.ChatRequest{Messages: []llm.Message{llm.NewTextMessage("user", "hi")}, Tools: tools})
		if err != nil {
			t.Error(err)
		}
		done <- resp
	}()

	var open []bridgeRequest
	for deadline := time.Now().Add(5 * time.Second); len(open) == 0 && time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		if open, err = claimOpen(dir); err != nil {
			t.Fatal(err)
		}
	}
	if len(open) != 1 || open[0].Task != "review_filter_task" || open[0].File != "a.go" {
		t.Fatalf("claimed %+v", open)
	}
	if again, _ := claimOpen(dir); len(again) != 0 {
		t.Fatalf("claimed twice: %+v", again)
	}
	prompt, _ := os.ReadFile(open[0].Prompt)
	if !strings.Contains(string(prompt), "approve_all_comments") || !strings.Contains(string(prompt), open[0].Response) {
		t.Fatalf("prompt lacks the tools or the response path:\n%s", prompt)
	}

	answer := `{"tool_calls":[{"name":"report_incorrect_comments","arguments":{"analysis":["c-0: wrong"],"comment_ids":["c-0"]}}]}`
	if err := os.WriteFile(filepath.Join(dir, "responses", open[0].ID+".json"), []byte(answer), 0o644); err != nil {
		t.Fatal(err)
	}
	resp := <-done
	calls := resp.ToolCalls()
	if len(calls) != 1 || calls[0].Function.Name != "report_incorrect_comments" {
		t.Fatalf("tool calls %+v", calls)
	}
	var args map[string]any
	if err := json.Unmarshal([]byte(calls[0].Function.Arguments), &args); err != nil || args["comment_ids"] == nil {
		t.Fatalf("arguments %q: %v", calls[0].Function.Arguments, err)
	}
}

func TestBridgeTextAnswerAndBadAnswer(t *testing.T) {
	resp, err := parseAnswer("1", []byte(`{"content":"plan text"}`))
	if err != nil || resp.Content() != "plan text" || len(resp.ToolCalls()) != 0 {
		t.Fatalf("%v %+v", err, resp)
	}
	// Arguments given as an already-encoded string are passed through.
	resp, err = parseAnswer("2", []byte(`{"tool_calls":[{"name":"task_done","arguments":"{\"state\":\"DONE\"}"}]}`))
	if err != nil || resp.ToolCalls()[0].Function.Arguments != `{"state":"DONE"}` {
		t.Fatalf("%v %+v", err, resp)
	}
	if _, err := parseAnswer("3", []byte(`{}`)); err == nil {
		t.Fatal("an empty answer must fail like a failed model call")
	}
	if _, err := parseAnswer("5", []byte(`{"error":"subagent wrote no answer","content":"x"}`)); err == nil {
		t.Fatal("an error answer must fail the call")
	}
	if _, err := parseAnswer("4", []byte(`not json`)); err == nil {
		t.Fatal("invalid JSON must fail")
	}
}

// Subagents paste the tool command into a shell: Bash eats unquoted backslashes and spaces,
// and PowerShell has no heredoc and needs & to run a quoted path.
func TestBridgeToolCommandSurvivesShells(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "with space")
	bin := filepath.Join(dir, "ocr")
	prompt := renderPrompt(bridgeRequest{ID: "0001", Task: "main_task"}, bin, dir)
	cmd := "'" + filepath.ToSlash(bin) + "' bridge tool '" + filepath.ToSlash(dir) + "' 0001"
	for _, want := range []string{"\n" + cmd + " <<'CALLS'\n", "\n'@ | & " + cmd + "\n"} {
		if !strings.Contains(prompt, want) {
			t.Fatalf("prompt lacks %q:\n%s", want, prompt)
		}
	}
}

// Windows PowerShell puts a byte order mark in front of UTF-8 it writes or pipes.
func TestBridgeByteOrderMark(t *testing.T) {
	if _, err := parseAnswer("1", []byte("\ufeff{\"content\": \"ok\"}")); err != nil {
		t.Fatal(err)
	}
	// Parsed calls get as far as the missing review; unparsed ones would say "not valid JSON".
	_, err := bridgeToolTurn(filepath.Join(t.TempDir(), "none"), "1", []byte("\ufeff[{\"name\": \"file_read\"}]"))
	if err == nil || !strings.Contains(err.Error(), "is the review running") {
		t.Fatalf("got %v", err)
	}
}

func TestBridgeProcessAlive(t *testing.T) {
	if !processAlive(os.Getpid()) {
		t.Fatal("this process is alive")
	}
	cmd := exec.Command(os.Args[0], "-test.run=^$")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	pid := cmd.Process.Pid
	if err := cmd.Wait(); err != nil {
		t.Fatal(err)
	}
	if processAlive(pid) {
		t.Fatal("an exited process must not count as alive")
	}
}

func TestBridgeOnlyForItsProvider(t *testing.T) {
	t.Setenv(bridgeDirEnv, "")
	if _, err := bridgeResolveEndpoint("", llm.ResolveOptions{Provider: bridgeProvider}); err == nil {
		t.Fatal("claude-code without a bridge directory must fail")
	}
	t.Setenv(bridgeDirEnv, t.TempDir())
	ep, err := bridgeResolveEndpoint("", llm.ResolveOptions{Provider: bridgeProvider, Model: "opus"})
	if err != nil || ep.Model != "opus" || ep.Provider != bridgeProvider {
		t.Fatalf("%v %+v", err, ep)
	}
}

// `ocr bridge tool` runs calls in the review process as one turn; the turn limit sends
// OCR's final-round message, failures escalate per tool, and comments are refused.
func TestBridgeToolTurns(t *testing.T) {
	dir := t.TempDir()
	c, err := newBridgeClient(dir)
	if err != nil {
		t.Fatal(err)
	}
	tpl := &template.Template{MaxToolRequestTimes: 2}
	activeBridge = c
	defer func() { activeBridge = nil }()
	bridgeTools(tool.NewRegistry(), tpl)

	turn := func(calls string) []toolResult {
		t.Helper()
		res, err := bridgeToolTurn(dir, "0007", []byte(calls))
		if err != nil {
			t.Fatal(err)
		}
		return res
	}
	r := turn(`[{"name":"code_comment","arguments":{}},{"name":"no_such_tool","arguments":{}}]`)
	if len(r) != 2 || !strings.Contains(r[0].Result, "answer file") || r[1].Result != tool.NotAvailableMsg {
		t.Fatalf("turn 1: %+v", r)
	}
	r = turn(`{"name":"no_such_tool","arguments":{}}`)
	if !strings.Contains(r[0].Result, "second consecutive failure") {
		t.Fatalf("turn 2: %+v", r)
	}
	r = turn(`{"name":"file_read","arguments":{"path":"a.go"}}`)
	if r[0].Result != bridgeGraceMessage {
		t.Fatalf("turn 3 should be over the limit of 2: %+v", r)
	}
	// Another request has its own budget.
	res, err := bridgeToolTurn(dir, "0008", []byte(`{"name":"no_such_tool"}`))
	if err != nil || res[0].Result != tool.NotAvailableMsg {
		t.Fatalf("other request: %v %+v", err, res)
	}
}

func TestBridgeHalfWrittenAnswer(t *testing.T) {
	path := filepath.Join(t.TempDir(), "0001.json")
	half := []byte(`{"content": "o`)
	if err := os.WriteFile(path, half, 0o644); err != nil {
		t.Fatal(err)
	}
	if !halfWritten(path, half) {
		t.Fatal("broken JSON written just now must be waited for")
	}
	if halfWritten(path, []byte(`{"content": "ok"}`)) {
		t.Fatal("whole JSON must be taken at once")
	}
	old := time.Now().Add(-time.Minute)
	if err := os.Chtimes(path, old, old); err != nil {
		t.Fatal(err)
	}
	if halfWritten(path, half) {
		t.Fatal("broken JSON left alone must be reported")
	}
}
