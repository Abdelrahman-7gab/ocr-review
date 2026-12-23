// SPDX-License-Identifier: Apache-2.0
//
// ocr-review's bridge, added to Open Code Review's CLI. build.sh copies it (and the
// per-OS alive_*.go) into cmd/opencodereview and routes loadLLMRuntime's endpoint and client through
// bridgeResolveEndpoint and bridgeNewClient. Everything else is OCR's own review.
//
// With --provider claude-code, every model request OCR makes (grouping, plan, each
// review round, re-location, filter, memory compression) is written to
// $OCR_BRIDGE_DIR/prompts/<id>.md and answered by a subagent of the coding agent running the skill, which writes
// $OCR_BRIDGE_DIR/responses/<id>.json. `ocr bridge next` hands the open requests to the
// coordinator. Any other provider goes through OCR's resolver and client untouched.
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/alibaba/open-code-review/internal/config/template"
	"github.com/alibaba/open-code-review/internal/llm"
	"github.com/alibaba/open-code-review/internal/tool"
	"github.com/spf13/cobra"
)

const (
	bridgeProvider = "claude-code"
	bridgeDirEnv   = "OCR_BRIDGE_DIR"
	bridgePoll     = 300 * time.Millisecond
)

func bridgeResolveEndpoint(cfgPath string, opts llm.ResolveOptions) (llm.ResolvedEndpoint, error) {
	if opts.Provider != bridgeProvider {
		return llm.ResolveEndpointWithOptions(cfgPath, opts)
	}
	if os.Getenv(bridgeDirEnv) == "" {
		return llm.ResolvedEndpoint{}, fmt.Errorf("--provider %s needs %s set to the bridge directory", bridgeProvider, bridgeDirEnv)
	}
	model := opts.Model
	if model == "" {
		model = "agent"
	}
	return llm.ResolvedEndpoint{Model: model, Provider: bridgeProvider, Protocol: llm.ProtocolAnthropic,
		Source: "claude-code bridge", AmbientAuth: true}, nil
}

func bridgeNewClient(ep llm.ResolvedEndpoint, collector *llm.RetryCollector, raw *llm.RawHolder) llm.LLMClient {
	if ep.Provider != bridgeProvider {
		return llm.NewLLMClient(ep, collector, raw)
	}
	c, err := newBridgeClient(os.Getenv(bridgeDirEnv))
	if err != nil {
		fmt.Fprintf(os.Stderr, "[ocr] bridge: %v\n", err)
		os.Exit(1)
	}
	activeBridge = c
	return c
}

// activeBridge is this process's bridge client, set when the review builds its LLM
// runtime; bridgeTools hands it the review's tool registry a moment later.
var activeBridge *bridgeClient

type bridgeClient struct {
	dir string
	bin string // this executable, for the `ocr bridge tool` command line in prompts
	n   atomic.Int64

	mu       sync.Mutex
	reg      *tool.Registry
	tpl      *template.Template
	rounds   map[string]int  // tool rounds used, per main_task request
	failures map[string]int  // consecutive failures, per request and tool
	running  map[string]bool // tool calls being served
}

func newBridgeClient(dir string) (*bridgeClient, error) {
	for _, sub := range []string{"requests", "prompts", "responses", "claimed", "tools"} {
		if err := os.MkdirAll(filepath.Join(dir, sub), 0o755); err != nil {
			return nil, err
		}
	}
	if err := os.WriteFile(filepath.Join(dir, "pid"), []byte(strconv.Itoa(os.Getpid())), 0o644); err != nil {
		return nil, err
	}
	bin, err := os.Executable()
	if err != nil {
		return nil, err
	}
	return &bridgeClient{dir: dir, bin: bin, rounds: map[string]int{}, failures: map[string]int{},
		running: map[string]bool{}}, nil
}

type bridgeRequest struct {
	ID        string        `json:"id"`
	Task      string        `json:"task"`
	File      string        `json:"file"`
	Prompt    string        `json:"prompt"`
	Response  string        `json:"response"`
	Messages  []llm.Message `json:"messages"`
	Tools     []llm.ToolDef `json:"tools,omitempty"`
	MaxTokens int           `json:"max_tokens,omitempty"`
}

// bridgeAnswer is what a subagent writes: the assistant turn, as text and/or tool calls.
// {"error": "..."} makes the call fail, as a provider error would.
type bridgeAnswer struct {
	Error     string  `json:"error"`
	Content   *string `json:"content"`
	ToolCalls []struct {
		Name      string          `json:"name"`
		Arguments json.RawMessage `json:"arguments"`
	} `json:"tool_calls"`
}

func (c *bridgeClient) CompletionsWithCtx(ctx context.Context, req llm.ChatRequest) (*llm.ChatResponse, error) {
	id := fmt.Sprintf("%04d", c.n.Add(1))
	meta, _ := llm.RequestMetaFromContext(ctx)
	r := bridgeRequest{ID: id, Task: meta.TaskType, File: meta.FilePath, Messages: req.Messages, Tools: req.Tools,
		MaxTokens: req.MaxTokens,
		Prompt:    filepath.Join(c.dir, "prompts", id+".md"),
		Response:  filepath.Join(c.dir, "responses", id+".json")}
	if err := os.WriteFile(r.Prompt, []byte(renderPrompt(r, c.bin, c.dir)), 0o644); err != nil {
		return nil, err
	}
	data, err := json.MarshalIndent(r, "", " ")
	if err != nil {
		return nil, err
	}
	// The request file goes last: `ocr bridge next` lists it only once the prompt exists.
	if err := writeAtomic(filepath.Join(c.dir, "requests", id+".json"), data); err != nil {
		return nil, err
	}
	for {
		if raw, err := os.ReadFile(r.Response); err == nil && !halfWritten(r.Response, raw) {
			return parseAnswer(id, raw)
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(bridgePoll):
		}
	}
}

// halfWritten reports whether an answer may still be on its way to disk: not every agent
// writes files in one step, so broken JSON counts only once the file has been left alone.
func halfWritten(path string, raw []byte) bool {
	if json.Valid(trimBOM(raw)) {
		return false
	}
	st, err := os.Stat(path)
	return err == nil && time.Since(st.ModTime()) < 3*time.Second
}

func parseAnswer(id string, raw []byte) (*llm.ChatResponse, error) {
	var a bridgeAnswer
	if err := json.Unmarshal(trimBOM(raw), &a); err != nil {
		return nil, fmt.Errorf("bridge response %s is not valid JSON: %w", id, err)
	}
	if a.Error != "" {
		return nil, fmt.Errorf("bridge request %s failed: %s", id, a.Error)
	}
	msg := llm.ResponseMessage{Role: "assistant", Content: a.Content}
	for i, tc := range a.ToolCalls {
		args := string(tc.Arguments)
		var s string
		if json.Unmarshal(tc.Arguments, &s) == nil {
			args = s // already a JSON-encoded string
		}
		if strings.TrimSpace(args) == "" || args == "null" {
			args = "{}"
		}
		msg.ToolCalls = append(msg.ToolCalls, llm.ToolCall{ID: fmt.Sprintf("call_%s_%d", id, i), Type: "function",
			Function: llm.FunctionCall{Name: tc.Name, Arguments: args}})
	}
	if a.Content == nil && len(msg.ToolCalls) == 0 {
		return nil, fmt.Errorf("bridge response %s has neither content nor tool_calls", id)
	}
	finish := "stop"
	if len(msg.ToolCalls) > 0 {
		finish = "tool_calls"
	}
	return &llm.ChatResponse{ID: "bridge-" + id, Choices: []llm.Choice{{Message: msg, FinishReason: finish}}}, nil
}

// trimBOM drops the UTF-8 byte order mark Windows PowerShell puts in front of what it writes.
func trimBOM(b []byte) []byte { return bytes.TrimPrefix(b, []byte("\ufeff")) }

func messageText(m llm.Message) string {
	if s, ok := m.Content.(string); ok {
		return s
	}
	if m.Content == nil {
		return ""
	}
	b, _ := json.MarshalIndent(m.Content, "", " ")
	return string(b)
}

func renderPrompt(r bridgeRequest, bin, dir string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "<ocr_request id=%q task=%q file=%q>\n\n", r.ID, r.Task, r.File)
	for _, m := range r.Messages {
		attrs := fmt.Sprintf("role=%q", m.Role)
		if m.ToolCallID != "" {
			attrs += fmt.Sprintf(" tool_call_id=%q", m.ToolCallID)
		}
		fmt.Fprintf(&b, "<message %s>\n%s\n", attrs, messageText(m))
		if len(m.ToolCalls) > 0 {
			calls, _ := json.MarshalIndent(m.ToolCalls, "", " ")
			fmt.Fprintf(&b, "<tool_calls>\n%s\n</tool_calls>\n", calls)
		}
		b.WriteString("</message>\n\n")
	}
	if len(r.Tools) > 0 {
		tools, _ := json.MarshalIndent(r.Tools, "", " ")
		fmt.Fprintf(&b, "<tools>\nThe tools OCR offers its model for this turn, as JSON schema:\n%s\n</tools>\n\n", tools)
	}
	b.WriteString("</ocr_request>\n\n<harness>\n")
	b.WriteString("You are the model Open Code Review (OCR) is calling. Give the assistant's next turn for the " +
		"conversation above, exactly as a model behind OCR's API would.\n\n")
	if r.Task == "main_task" {
		fmt.Fprintf(&b, "Investigate only through OCR's own read tools above (file_read, file_read_diff, code_search, "+
			"file_find): OCR runs them for you inside this review, on the exact version under review. Call them "+
			"from a shell, one turn per command, with one call or a JSON array of calls (several calls in one "+
			"command count as one turn, as in OCR). In Bash (including Git Bash):\n\n"+
			"'%[1]s' bridge tool '%[2]s' %[3]s <<'CALLS'\n"+
			"[{\"name\": \"file_read\", \"arguments\": {\"path\": \"...\"}}, {\"name\": \"code_search\", \"arguments\": {...}}]\n"+
			"CALLS\n\n"+
			"In PowerShell, send the same JSON this way instead (write non-ASCII characters as \\uXXXX):\n\n"+
			"@'\n[...]\n'@ | & '%[1]s' bridge tool '%[2]s' %[3]s\n\n"+
			"It prints each result as OCR would hand it to its model. Do not read the repository any other way "+
			"(no file, search or git tools of your own): this review sees only what OCR's tools return. When you are done, put "+
			"every code_comment call (one call may carry several comments) followed by task_done in your answer "+
			"file; those two never go through the command.\n\n", filepath.ToSlash(bin), filepath.ToSlash(dir), r.ID)
	} else if len(r.Tools) > 0 {
		b.WriteString("Answer only by calling the tools above, following the instructions in the conversation. " +
			"Use no tools of your own except to write your answer file.\n\n")
	} else {
		b.WriteString("Answer with text only, following the instructions in the conversation. Use no tools of " +
			"your own except to write your answer file.\n\n")
	}
	fmt.Fprintf(&b, "Write your answer to the file %s as UTF-8 JSON, in one go (with your file-writing tool if you have one):\n", r.Response)
	if len(r.Tools) > 0 {
		b.WriteString(`{"tool_calls": [{"name": "<tool>", "arguments": {...}}, ...]}` +
			"\n(add \"content\": \"...\" only for text you want to say besides the calls).\n")
	} else {
		b.WriteString(`{"content": "<your whole answer>"}` + "\n")
	}
	b.WriteString("Final message: one line, \"written\".\n</harness>\n")
	return b.String()
}

func writeAtomic(path string, data []byte) error {
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// ---------- ocr bridge next ----------

var bridgeCmd = &cobra.Command{
	Use:    "bridge",
	Short:  "Coding-agent bridge for --provider claude-code (ocr-review)",
	Hidden: true,
	Args:   cobra.NoArgs,
	RunE:   func(cmd *cobra.Command, _ []string) error { return cmd.Help() },
}

var bridgeWait time.Duration

var bridgeNextCmd = &cobra.Command{
	Use:   "next <dir>",
	Short: "Wait for the review's open model requests, claim them and print one JSON line each",
	Long: "Blocks until there is at least one request no subagent has claimed, then prints each as a JSON line " +
		"(id, task, file, prompt, response). Prints {\"status\":\"finished\"} once the review process has exited " +
		"and {\"status\":\"waiting\"} if --wait passes with nothing new.",
	Args: cobra.ExactArgs(1),
	RunE: func(_ *cobra.Command, args []string) error {
		return bridgeNext(args[0], bridgeWait)
	},
}

func init() {
	bridgeNextCmd.Flags().DurationVar(&bridgeWait, "wait", 2*time.Minute, "how long to wait for a new request")
	bridgeCmd.AddCommand(bridgeNextCmd)
	bridgeCmd.AddCommand(bridgeToolCmd)
	rootCmd.AddCommand(bridgeCmd)
}

func bridgeNext(dir string, wait time.Duration) error {
	enc := json.NewEncoder(os.Stdout)
	deadline := time.Now().Add(wait)
	for {
		open, err := claimOpen(dir)
		if err != nil {
			return err
		}
		if len(open) > 0 {
			for _, r := range open {
				if err := enc.Encode(map[string]string{"id": r.ID, "task": r.Task, "file": r.File,
					"prompt": r.Prompt, "response": r.Response}); err != nil {
					return err
				}
			}
			return nil
		}
		if !reviewAlive(dir) {
			return enc.Encode(map[string]string{"status": "finished"})
		}
		if time.Now().After(deadline) {
			return enc.Encode(map[string]string{"status": "waiting"})
		}
		time.Sleep(bridgePoll)
	}
}

func claimOpen(dir string) ([]bridgeRequest, error) {
	entries, err := os.ReadDir(filepath.Join(dir, "requests"))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var open []bridgeRequest
	for _, e := range entries {
		id, ok := strings.CutSuffix(e.Name(), ".json")
		if !ok {
			continue
		}
		claim := filepath.Join(dir, "claimed", id)
		f, err := os.OpenFile(claim, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
		if err != nil {
			continue // claimed already
		}
		f.Close()
		raw, err := os.ReadFile(filepath.Join(dir, "requests", e.Name()))
		if err != nil {
			return nil, err
		}
		var r bridgeRequest
		if err := json.Unmarshal(raw, &r); err != nil {
			return nil, fmt.Errorf("request %s: %w", id, err)
		}
		open = append(open, r)
	}
	sort.Slice(open, func(i, j int) bool { return open[i].ID < open[j].ID })
	return open, nil
}

func reviewAlive(dir string) bool {
	raw, err := os.ReadFile(filepath.Join(dir, "pid"))
	if err != nil {
		return true // the review has not made its client yet
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(raw)))
	return err == nil && processAlive(pid)
}

// ---------- OCR's read tools, run inside the review ----------
//
// A subagent cannot take a tool result in the middle of its turn the way OCR's model does,
// so `ocr bridge tool` sends its calls to the running review, which runs them with the
// registry OCR built for this review (same snapshot, same sides, same limits) and prints
// the results. Turns are counted per main_task request against MAX_TOOL_REQUEST_TIMES,
// and failures escalate per tool, as OCR's runner does.

// Verbatim from internal/reviewtask/task.go (NewRunner's grace round), which keeps it unexported.
const bridgeGraceMessage = "Your review budget is exhausted. This is your FINAL round. You may ONLY:\n" +
	"- Call code_comment to submit any findings you have identified but not yet reported.\n" +
	"- Call task_done if you have nothing more to report.\n" +
	"No other tools are available. Do not attempt further analysis."

// bridgeTools receives the tool registry review_cmd.go builds (build.sh routes it here).
func bridgeTools(reg *tool.Registry, tpl *template.Template) *tool.Registry {
	if c := activeBridge; c != nil {
		c.mu.Lock()
		c.reg, c.tpl = reg, tpl
		c.mu.Unlock()
		go c.serveTools()
	}
	return reg
}

type toolCall struct {
	Name      string          `json:"name"`
	Arguments json.RawMessage `json:"arguments"`
}

type toolBatch struct {
	Request string     `json:"request"`
	Calls   []toolCall `json:"calls"`
}

type toolResult struct {
	Name   string `json:"name"`
	Result string `json:"result"`
}

func (c *bridgeClient) serveTools() {
	dir := filepath.Join(c.dir, "tools")
	for {
		entries, _ := os.ReadDir(dir)
		for _, e := range entries {
			name, ok := strings.CutSuffix(e.Name(), ".req.json")
			if !ok {
				continue
			}
			c.mu.Lock()
			busy := c.running[name]
			c.running[name] = true
			c.mu.Unlock()
			if !busy {
				go c.serveBatch(dir, name)
			}
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func (c *bridgeClient) serveBatch(dir, name string) {
	var results []toolResult
	raw, err := os.ReadFile(filepath.Join(dir, name+".req.json"))
	var batch toolBatch
	if err == nil {
		err = json.Unmarshal(raw, &batch)
	}
	if err != nil {
		results = []toolResult{{Name: "", Result: "Error: could not read the tool calls: " + err.Error()}}
	} else {
		results = c.runTurn(batch)
	}
	data, _ := json.Marshal(results)
	_ = writeAtomic(filepath.Join(dir, name+".res.json"), data)
	_ = os.Remove(filepath.Join(dir, name+".req.json"))
}

// runTurn is one model turn's tool calls, following reviewtask.Runner.executeToolCall.
func (c *bridgeClient) runTurn(b toolBatch) []toolResult {
	c.mu.Lock()
	max := 0
	if c.tpl != nil {
		max = c.tpl.MaxToolRequestTimes
	}
	c.rounds[b.Request]++
	spent := max > 0 && c.rounds[b.Request] > max
	c.mu.Unlock()
	var out []toolResult
	for _, call := range b.Calls {
		if spent {
			out = append(out, toolResult{call.Name, bridgeGraceMessage})
			continue
		}
		out = append(out, toolResult{call.Name, c.runTool(b.Request, call)})
	}
	return out
}

func (c *bridgeClient) runTool(request string, call toolCall) string {
	switch call.Name {
	case tool.CodeComment.Name(), tool.TaskDone.Name():
		return "Error: " + call.Name + " goes in your answer file, not through this command."
	}
	p, found := c.reg.Get(call.Name)
	if !found {
		return c.failure(request, call.Name, tool.NotAvailableMsg)
	}
	var args map[string]any
	if len(call.Arguments) > 0 && string(call.Arguments) != "null" {
		if err := json.Unmarshal(call.Arguments, &args); err != nil {
			return c.failure(request, call.Name, fmt.Sprintf("Error parsing tool arguments for %s: %v", call.Name, err))
		}
	}
	if args == nil {
		args = map[string]any{}
	}
	result, err := p.Execute(context.Background(), args)
	if err != nil {
		var pathErr *tool.FileReadPathError
		if call.Name == tool.FileRead.Name() && errors.As(err, &pathErr) {
			return err.Error()
		}
		return c.failure(request, call.Name, fmt.Sprintf("Error executing tool %s: %v", call.Name, err))
	}
	c.mu.Lock()
	delete(c.failures, request+"\x00"+call.Name)
	c.mu.Unlock()
	return result
}

// failure follows reviewtask's toolFailureResult: the second consecutive failure of a tool
// adds a warning, later ones skip it.
func (c *bridgeClient) failure(request, name, msg string) string {
	c.mu.Lock()
	key := request + "\x00" + name
	c.failures[key]++
	n := c.failures[key]
	c.mu.Unlock()
	switch n {
	case 1:
		return msg
	case 2:
		return fmt.Sprintf("%s\nThis is the second consecutive failure calling %s for this task. "+
			"Fix your arguments, or call task_done if you have nothing further to report.", msg, name)
	default:
		return fmt.Sprintf("%s has failed repeatedly for this task and has been skipped; it will not be retried further. "+
			"Move on to your next finding, or call task_done if you have nothing further to report.", name)
	}
}

var bridgeToolCmd = &cobra.Command{
	Use:   "tool <dir> <request-id> [calls-json]",
	Short: "Run OCR's read tools inside the running review, as one model turn",
	Long: "Takes one call {\"name\", \"arguments\"} or a JSON array of calls (as the third argument or on stdin), " +
		"has the running review execute them with its own tool registry, and prints each result.",
	Args: cobra.RangeArgs(2, 3),
	RunE: func(_ *cobra.Command, args []string) error {
		var raw []byte
		if len(args) == 3 {
			raw = []byte(args[2])
		} else {
			var err error
			if raw, err = io.ReadAll(os.Stdin); err != nil {
				return err
			}
		}
		results, err := bridgeToolTurn(args[0], args[1], raw)
		if err != nil {
			return err
		}
		for i, r := range results {
			if len(results) == 1 {
				fmt.Println(r.Result)
				break
			}
			fmt.Printf("<result index=\"%d\" tool=%q>\n%s\n</result>\n", i, r.Name, r.Result)
		}
		return nil
	},
}

func bridgeToolTurn(dir, request string, raw []byte) ([]toolResult, error) {
	var calls []toolCall
	text := strings.TrimSpace(string(trimBOM(raw)))
	if strings.HasPrefix(text, "[") {
		if err := json.Unmarshal([]byte(text), &calls); err != nil {
			return nil, fmt.Errorf("calls are not valid JSON: %w", err)
		}
	} else {
		var one toolCall
		if err := json.Unmarshal([]byte(text), &one); err != nil {
			return nil, fmt.Errorf("call is not valid JSON: %w", err)
		}
		calls = []toolCall{one}
	}
	if len(calls) == 0 {
		return nil, errors.New("no tool calls given")
	}
	data, err := json.Marshal(toolBatch{Request: request, Calls: calls})
	if err != nil {
		return nil, err
	}
	name := fmt.Sprintf("%s-%d", request, time.Now().UnixNano())
	tools := filepath.Join(dir, "tools")
	if err := writeAtomic(filepath.Join(tools, name+".req.json"), data); err != nil {
		return nil, fmt.Errorf("is the review running with this bridge directory? %w", err)
	}
	res := filepath.Join(tools, name+".res.json")
	for {
		if out, err := os.ReadFile(res); err == nil {
			var results []toolResult
			if err := json.Unmarshal(out, &results); err != nil {
				return nil, err
			}
			return results, nil
		}
		if !reviewAlive(dir) {
			return nil, errors.New("the review has exited; its tools are no longer available")
		}
		time.Sleep(50 * time.Millisecond)
	}
}
