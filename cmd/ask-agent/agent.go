package main

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

// RunTurn executes a claude or codex turn for the given chat.
// It emits streaming JSON events to the emit function.
func (s *Store) RunTurn(chat map[string]any, revision int, mode, prompt string, emit func(map[string]any)) {
	if err := validateChat(chat); err != nil {
		emit(map[string]any{"type": "complete", "answer": nil, "error": err.Error()})
		return
	}

	agent, _ := chat["agent"].(string)
	cwd, _ := chat["cwd"].(string)
	key, _ := chat["key"].(string)

	// Acquire turn lock (non-blocking).
	turnPath, err := s.turnLockPath(cwd, key)
	if err != nil {
		emit(map[string]any{"type": "complete", "answer": nil, "error": err.Error()})
		return
	}
	turn, err := openLocked(turnPath, true, false)
	if err != nil {
		emit(map[string]any{"type": "complete", "answer": nil, "error": "conversation is working in another process"})
		return
	}
	defer turn.Close()

	// Mark as interrupted (will be cleared on success).
	chat = cloneMap(chat)
	chat["interrupted"] = true
	if agent == "claude" {
		if _, ok := chat["id"].(string); !ok {
			chat["id"] = newUUID()
		}
	}

	jPath, _ := s.journalPath(cwd, key)
	if err := os.MkdirAll(filepath.Dir(jPath), 0700); err != nil {
		emit(map[string]any{"type": "complete", "answer": nil, "error": err.Error()})
		return
	}
	jf, err := os.OpenFile(jPath, os.O_RDWR|os.O_CREATE, 0600)
	if err != nil {
		emit(map[string]any{"type": "complete", "answer": nil, "error": err.Error()})
		return
	}
	defer jf.Close()
	if err := lockFile(jf, true); err != nil {
		emit(map[string]any{"type": "complete", "answer": nil, "error": err.Error()})
		return
	}

	revision, err = s.internalSave(chat, revision, jf)
	if err != nil {
		emit(map[string]any{"type": "complete", "answer": nil, "error": err.Error()})
		return
	}
	warning := s.indexWarning()
	emit(map[string]any{
		"type":     "accepted",
		"revision": revision,
		"id":       chat["id"],
		"started":  boolVal(chat["started"]),
	})

	// Create work directory for temp files.
	workDir := filepath.Join(s.Root, "work")
	if err := os.MkdirAll(workDir, 0700); err != nil {
		emit(errorComplete(err.Error(), chat, revision, warning))
		return
	}
	tmpDir, err := os.MkdirTemp(workDir, "turn-")
	if err != nil {
		emit(errorComplete(err.Error(), chat, revision, warning))
		return
	}
	defer os.RemoveAll(tmpDir)

	outputPath := filepath.Join(tmpDir, "answer.txt")
	command := agentCommand(chat, mode, outputPath)

	// Set up subprocess stdin with the prompt.
	stdinR, stdinW, err := os.Pipe()
	if err != nil {
		emit(errorComplete(err.Error(), chat, revision, warning))
		return
	}
	go func() {
		stdinW.WriteString(prompt)
		stdinW.Close()
	}()

	cmd := exec.Command(command[0], command[1:]...)
	cmd.Dir = cwd
	cmd.Stdin = stdinR
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	// Pass the turn lock fd to the child so the lock is held if the supervisor dies.
	cmd.ExtraFiles = []*os.File{turn.File}

	stdout, err := cmd.StdoutPipe()
	if err != nil {
		stdinR.Close()
		emit(errorComplete(err.Error(), chat, revision, warning))
		return
	}
	var stderrBuf strings.Builder
	stderrPipe, _ := cmd.StderrPipe()

	if err := cmd.Start(); err != nil {
		stdinR.Close()
		emit(errorComplete(err.Error(), chat, revision, warning))
		return
	}
	stdinR.Close()

	go func() {
		io.Copy(&stderrBuf, stderrPipe)
	}()

	var answer, agentError string
	var completion map[string]any

	scanner := bufio.NewScanner(stdout)
	scanner.Buffer(make([]byte, 1024*1024), 1024*1024)
	for scanner.Scan() {
		line := scanner.Text()
		var event map[string]any
		if err := json.Unmarshal([]byte(line), &event); err != nil {
			continue
		}
		// Update session ID when agent confirms it.
		var session string
		if agent == "codex" {
			if event["type"] == "thread.started" {
				session, _ = event["thread_id"].(string)
			}
		} else {
			if event["type"] == "system" && event["subtype"] == "init" {
				session, _ = event["session_id"].(string)
			}
		}
		if session != "" {
			chat["id"], chat["started"] = session, true
			revision, _ = s.internalSave(chat, revision, jf)
			emit(map[string]any{
				"type":     "session",
				"id":       session,
				"started":  true,
				"revision": revision,
			})
		}
		if progress := agentProgress(agent, event); progress != nil {
			emit(progress)
		}
		// Error events.
		if event["type"] == "error" || event["type"] == "turn.failed" {
			detail := event["error"]
			msg, _ := event["message"].(string)
			if msg == "" {
				if dm, ok := detail.(map[string]any); ok {
					msg, _ = dm["message"].(string)
				} else if ds, ok := detail.(string); ok {
					msg = ds
				}
			}
			agentError = msg
		}
		// Claude result event.
		if agent == "claude" && event["type"] == "result" {
			if isErr, _ := event["is_error"].(bool); isErr {
				if r, _ := event["result"].(string); r != "" {
					agentError = r
				} else {
					agentError = "claude request failed"
				}
			} else {
				answer, _ = event["result"].(string)
			}
		}
	}

	code := 0
	if err := cmd.Wait(); err != nil {
		if exitErr, ok := err.(*exec.ExitError); ok {
			code = exitErr.ExitCode()
		}
	}

	// Codex writes final answer to output file.
	if agent == "codex" {
		if data, err := os.ReadFile(outputPath); err == nil {
			answer = string(data)
		}
	}

	stderr := stderrBuf.String()
	if len(stderr) > 4000 {
		stderr = stderr[len(stderr)-4000:]
	}
	stderr = strings.TrimSpace(stderr)

	if code != 0 && agentError == "" {
		if stderr != "" {
			agentError = stderr
		} else {
			agentError = fmt.Sprintf("agent exited with status %d", code)
		}
	}
	if agentError == "" && answer == "" {
		agentError = "agent exited without a response"
	}
	if agentError == "" {
		if started, _ := chat["started"].(bool); !started {
			agentError = "agent did not confirm a session ID"
		}
	}

	chat["interrupted"] = false
	chat["failed"] = agentError != ""
	messages, _ := chat["messages"].([]any)
	if len(messages) > 0 {
		if lastMsg, ok := messages[len(messages)-1].(map[string]any); ok {
			if agentError != "" {
				lastMsg["text"] = "**Error:** " + agentError
			} else {
				lastMsg["text"] = strings.TrimSpace(answer)
			}
		}
	}
	if agentError == "" {
		delete(chat, "context")
	}

	revision, _ = s.internalSave(chat, revision, jf)
	warning = s.indexWarning()

	completion = map[string]any{
		"type":     "complete",
		"revision": revision,
		"id":       chat["id"],
		"started":  boolVal(chat["started"]),
		"warning":  nullIfEmpty(warning),
	}
	if agentError != "" {
		completion["answer"] = nil
		completion["error"] = agentError
	} else {
		completion["answer"] = strings.TrimSpace(answer)
		completion["error"] = nil
	}
	emit(completion)
}

func agentCommand(chat map[string]any, mode, output string) []string {
	agent, _ := chat["agent"].(string)
	review, _ := chat["review"].(bool)
	started, _ := chat["started"].(bool)
	id, _ := chat["id"].(string)
	edit := mode == "edit" && !review
	sandbox := "read-only"
	if edit {
		sandbox = "workspace-write"
	}
	if agent == "codex" {
		if started {
			return []string{"codex", "exec", "resume", "--skip-git-repo-check", "--json",
				"-c", `sandbox_mode="` + sandbox + `"`, "-o", output, id, "-"}
		}
		return []string{"codex", "exec", "--sandbox", sandbox, "--skip-git-repo-check", "--json", "-o", output, "-"}
	}
	// claude
	tools := ""
	if !review {
		if edit {
			tools = "Read,Grep,Glob,Edit,Write"
		} else {
			tools = "Read,Grep,Glob"
		}
	}
	resumeFlag := "--session-id"
	if started {
		resumeFlag = "--resume"
	}
	cmd := []string{
		"claude", "-p",
		"--tools", tools,
		"--output-format", "stream-json",
		"--verbose",
		"--include-partial-messages",
		resumeFlag, id,
	}
	if edit {
		cmd = append(cmd, "--permission-mode", "acceptEdits")
	}
	return cmd
}

func agentProgress(agent string, event map[string]any) map[string]any {
	progress := map[string]any{"type": "progress"}
	parentID, _ := event["parent_tool_use_id"].(string)

	if agent == "codex" {
		kind, _ := event["type"].(string)
		item, _ := event["item"].(map[string]any)
		switch kind {
		case "turn.started":
			progress["activity"] = "Thinking…"
		default:
			if strings.HasPrefix(kind, "item.") && item != nil {
				itemType, _ := item["type"].(string)
				switch itemType {
				case "agent_message":
					if text, ok := item["text"].(string); ok {
						progress["text"] = text
						progress["activity"] = "Writing response…"
					}
				case "command_execution":
					status, _ := item["status"].(string)
					cmd, _ := item["command"].(string)
					exit, _ := item["exit_code"].(float64)
					failed := status == "failed" || (exit != 0 && item["exit_code"] != nil)
					var prefix string
					if failed {
						prefix = "Failed: "
					} else if kind == "item.completed" {
						prefix = "Finished: "
					} else {
						prefix = "Running: "
					}
					progress["activity"] = prefix + cmd
				case "file_change":
					changes, _ := item["changes"].([]any)
					var paths []string
					for _, c := range changes {
						if cm, ok := c.(map[string]any); ok {
							if p, ok := cm["path"].(string); ok {
								paths = append(paths, p)
							}
						}
					}
					status, _ := item["status"].(string)
					prefix := "Updating files: "
					if status == "failed" {
						prefix = "Failed: updating files: "
					}
					progress["activity"] = prefix + strings.Join(paths, ", ")
				case "mcp_tool_call":
					tool, _ := item["tool"].(string)
					status, _ := item["status"].(string)
					if status == "failed" {
						progress["activity"] = "Failed: " + tool
					} else {
						progress["activity"] = "Using tool: " + tool
					}
				case "web_search":
					q, _ := item["query"].(string)
					progress["activity"] = "Searching: " + q
				case "reasoning", "todo_list":
					progress["activity"] = "Planning…"
				}
			}
		}
	} else if parentID == "" {
		kind, _ := event["type"].(string)
		switch kind {
		case "stream_event":
			streamed, _ := event["event"].(map[string]any)
			if streamed == nil {
				break
			}
			stype, _ := streamed["type"].(string)
			block, _ := streamed["content_block"].(map[string]any)
			delta, _ := streamed["delta"].(map[string]any)
			if stype == "content_block_start" && block != nil {
				if block["type"] == "tool_use" {
					name, _ := block["name"].(string)
					progress["activity"] = "Using tool: " + name
				}
			} else if delta != nil {
				if delta["type"] == "text_delta" {
					if text, ok := delta["text"].(string); ok {
						progress["delta"] = text
						progress["activity"] = "Writing response…"
					}
				}
			}
		case "assistant":
			msg, _ := event["message"].(map[string]any)
			if msg == nil {
				break
			}
			content, _ := msg["content"].([]any)
			var texts []string
			var tools []string
			for _, b := range content {
				bm, ok := b.(map[string]any)
				if !ok {
					continue
				}
				if bm["type"] == "text" {
					if text, ok := bm["text"].(string); ok {
						texts = append(texts, text)
					}
				}
				if bm["type"] == "tool_use" {
					name, _ := bm["name"].(string)
					tools = append(tools, name)
				}
			}
			if len(texts) > 0 {
				progress["text"] = strings.Join(texts, "\n")
				progress["activity"] = "Writing response…"
			}
			if len(tools) > 0 {
				progress["activity"] = "Using tool: " + tools[len(tools)-1]
			}
		case "user":
			msg, _ := event["message"].(map[string]any)
			if msg == nil {
				break
			}
			content, _ := msg["content"].([]any)
			for _, b := range content {
				bm, ok := b.(map[string]any)
				if !ok {
					continue
				}
				if bm["type"] == "tool_result" {
					if isErr, _ := bm["is_error"].(bool); isErr {
						var text string
						switch c := bm["content"].(type) {
						case string:
							text = c
						case []any:
							var parts []string
							for _, part := range c {
								if pm, ok := part.(map[string]any); ok {
									if t, ok := pm["text"].(string); ok {
										parts = append(parts, t)
									}
								}
							}
							text = strings.Join(parts, " ")
						}
						if text == "" {
							text = "tool call"
						}
						progress["activity"] = "Failed: " + text
					}
				}
			}
		case "system":
			if event["subtype"] == "api_retry" {
				attempt, _ := event["attempt"].(float64)
				progress["activity"] = fmt.Sprintf("Retrying request (attempt %d)…", int(attempt))
			}
		}
	}

	if act, ok := progress["activity"].(string); ok {
		progress["activity"] = clampActivity(act)
	}
	if len(progress) > 1 {
		return progress
	}
	return nil
}

func errorComplete(msg string, chat map[string]any, revision int, warning string) map[string]any {
	out := map[string]any{
		"type":     "complete",
		"answer":   nil,
		"error":    msg,
		"revision": revision,
		"id":       chat["id"],
		"started":  boolVal(chat["started"]),
	}
	if warning != "" {
		out["warning"] = warning
	}
	return out
}

func boolVal(v any) bool {
	b, _ := v.(bool)
	return b
}

func nullIfEmpty(s string) any {
	if s == "" {
		return nil
	}
	return s
}

func newUUID() string {
	b := make([]byte, 16)
	// Use time-based pseudo-UUID (not cryptographic, but sufficient for session IDs).
	t := time.Now().UnixNano()
	for i := range b {
		b[i] = byte(t >> (i * 8))
	}
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return fmt.Sprintf("%08x-%04x-%04x-%04x-%012x",
		b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}
