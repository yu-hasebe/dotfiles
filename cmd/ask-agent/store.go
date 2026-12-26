package main

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"syscall"
	"time"
)

var validKey = regexp.MustCompile(`^[a-f0-9]{64}$`)

// Store manages conversation journals and the search index.
type Store struct {
	Root string
}

// journalPath returns the JSONL file path for a conversation.
func (s *Store) journalPath(cwd, key string) (string, error) {
	if !validKey.MatchString(key) {
		return "", fmt.Errorf("invalid conversation key")
	}
	project := fmt.Sprintf("%x", sha256.Sum256([]byte(cwd)))
	return filepath.Join(s.Root, "journal", project, key+".jsonl"), nil
}

func (s *Store) turnLockPath(cwd, key string) (string, error) {
	p, err := s.journalPath(cwd, key)
	if err != nil {
		return "", err
	}
	return p[:len(p)-len(".jsonl")] + ".lock", nil
}

// busy returns true if a turn is currently running for this conversation.
func (s *Store) busy(cwd, key string) bool {
	p, err := s.turnLockPath(cwd, key)
	if err != nil {
		return false
	}
	f, err := openLocked(p, true, false)
	if err != nil {
		return true
	}
	f.Close()
	return false
}

func (s *Store) view(data map[string]any, revision int) map[string]any {
	out := cloneMap(data)
	out["revision"] = revision
	cwd, _ := data["cwd"].(string)
	key, _ := data["key"].(string)
	out["active"] = s.busy(cwd, key)
	return out
}

// internalSave writes a patch event to the journal under an already-held journal lock.
func (s *Store) internalSave(chat map[string]any, expectedRevision int, f *os.File) (int, error) {
	if err := validateChat(chat); err != nil {
		return 0, err
	}
	previous, revision, deleted, committed, err := replay(f)
	if err != nil {
		return 0, err
	}
	if deleted {
		return 0, fmt.Errorf("conversation was deleted; start a new conversation")
	}
	if revision > 0 {
		for _, field := range []string{"key", "cwd", "agent"} {
			if previous[field] != chat[field] {
				return 0, fmt.Errorf("conversation identity cannot change")
			}
		}
		if c, ok := previous["created"]; ok {
			chat = cloneMap(chat)
			chat["created"] = c
		}
	}
	if mapsEqual(previous, chat) {
		if err := durable(f); err != nil {
			return 0, err
		}
		return revision, nil
	}
	if revision != expectedRevision {
		return 0, fmt.Errorf("conversation changed elsewhere; reload it with :AgentSearch")
	}
	event := createPatch(previous, chat, revision)
	if err := appendEvent(f, event, committed); err != nil {
		return 0, err
	}
	return revision + 1, nil
}

func (s *Store) Save(chat map[string]any, revision int) (map[string]any, error) {
	cwd, _ := chat["cwd"].(string)
	key, _ := chat["key"].(string)
	turnPath, err := s.turnLockPath(cwd, key)
	if err != nil {
		return nil, err
	}
	turn, err := openLocked(turnPath, true, false)
	if err != nil {
		return nil, fmt.Errorf("conversation is working in another process")
	}
	defer turn.Close()

	jPath, _ := s.journalPath(cwd, key)
	if err := os.MkdirAll(filepath.Dir(jPath), 0700); err != nil {
		return nil, err
	}
	jf, err := os.OpenFile(jPath, os.O_RDWR|os.O_CREATE, 0600)
	if err != nil {
		return nil, err
	}
	defer jf.Close()
	if err := lockFile(jf, true); err != nil {
		return nil, err
	}

	rev, err := s.internalSave(chat, revision, jf)
	if err != nil {
		return nil, err
	}
	warning := s.indexWarning()
	result := map[string]any{"revision": rev}
	if warning != "" {
		result["warning"] = warning
	}
	return result, nil
}

func (s *Store) Delete(cwd, key string, revision int) (map[string]any, error) {
	jPath, err := s.journalPath(cwd, key)
	if err != nil {
		return nil, err
	}
	turnPath, _ := s.turnLockPath(cwd, key)
	turn, err := openLocked(turnPath, true, false)
	if err != nil {
		return nil, fmt.Errorf("conversation is working in another process")
	}
	defer turn.Close()

	jf, err := os.OpenFile(jPath, os.O_RDWR|os.O_CREATE, 0600)
	if err != nil {
		return nil, err
	}
	defer jf.Close()
	if err := lockFile(jf, true); err != nil {
		return nil, err
	}

	_, current, deleted, committed, err := replay(jf)
	if err != nil {
		return nil, err
	}
	if !deleted {
		if current != revision {
			return nil, fmt.Errorf("conversation changed elsewhere; reload it before deleting")
		}
		event := map[string]any{
			"v":   1,
			"seq": current + 1,
			"op":  "delete",
			"at":  float64(time.Now().UnixNano()) / 1e9,
		}
		if err := appendEvent(jf, event, committed); err != nil {
			return nil, err
		}
	} else {
		if err := durable(jf); err != nil {
			return nil, err
		}
	}
	warning := s.indexWarning()
	result := map[string]any{}
	if warning != "" {
		result["warning"] = warning
	}
	return result, nil
}

func (s *Store) get(cwd, key string) (map[string]any, int, error) {
	jPath, err := s.journalPath(cwd, key)
	if err != nil {
		return nil, 0, err
	}
	jf, err := os.OpenFile(jPath, os.O_RDWR|os.O_CREATE, 0600)
	if err != nil {
		return nil, 0, err
	}
	defer jf.Close()
	if err := lockFile(jf, false); err != nil {
		return nil, 0, err
	}
	data, revision, deleted, _, err := replay(jf)
	if err != nil {
		return nil, 0, err
	}
	if deleted || revision == 0 {
		return nil, 0, nil
	}
	if err := validateChat(data); err != nil {
		return nil, 0, err
	}
	return data, revision, nil
}

func (s *Store) Get(cwd, key string) (map[string]any, error) {
	data, revision, err := s.get(cwd, key)
	if err != nil || data == nil {
		return nil, err
	}
	return s.view(data, revision), nil
}

func (s *Store) Load(cwd string) ([]map[string]any, error) {
	project := fmt.Sprintf("%x", sha256.Sum256([]byte(cwd)))
	dir := filepath.Join(s.Root, "journal", project)
	entries, err := os.ReadDir(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return []map[string]any{}, nil
		}
		return nil, err
	}
	var chats []map[string]any
	for _, e := range entries {
		if filepath.Ext(e.Name()) != ".jsonl" {
			continue
		}
		key := e.Name()[:len(e.Name())-len(".jsonl")]
		if !validKey.MatchString(key) {
			continue
		}
		chat, err := s.Get(cwd, key)
		if err != nil || chat == nil {
			continue
		}
		chats = append(chats, chat)
	}
	// Sort by created time
	for i := 1; i < len(chats); i++ {
		for j := i; j > 0; j-- {
			a, _ := chats[j-1]["created"].(float64)
			b, _ := chats[j]["created"].(float64)
			if a <= b {
				break
			}
			chats[j-1], chats[j] = chats[j], chats[j-1]
		}
	}
	return chats, nil
}

func (s *Store) Preference(agent *string) (string, error) {
	path := filepath.Join(s.Root, "settings.jsonl")
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return "", err
	}
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0600)
	if err != nil {
		return "", err
	}
	defer f.Close()
	if err := lockFile(f, true); err != nil {
		return "", err
	}
	data, revision, _, committed, err := replay(f)
	if err != nil {
		return "", err
	}
	if agent != nil {
		if *agent != "codex" && *agent != "claude" {
			return "", fmt.Errorf("choose codex or claude")
		}
		desired := map[string]any{"default_agent": *agent}
		if !mapsEqual(data, desired) {
			event := createPatch(data, desired, revision)
			if err := appendEvent(f, event, committed); err != nil {
				return "", err
			}
			data = desired
		} else {
			if err := durable(f); err != nil {
				return "", err
			}
		}
	}
	if v, ok := data["default_agent"].(string); ok {
		return v, nil
	}
	return "codex", nil
}

// --- journal helpers ---

func replay(f *os.File) (data map[string]any, revision int, deleted bool, committed int64, err error) {
	if _, err = f.Seek(0, io.SeekStart); err != nil {
		return
	}
	data = make(map[string]any)
	r := bufio.NewReader(f)
	for {
		line, readErr := r.ReadBytes('\n')
		// Empty read at EOF = journal is empty or fully consumed.
		if len(line) == 0 {
			return
		}
		// Incomplete final line (no newline) = uncommitted tail, stop.
		if line[len(line)-1] != '\n' {
			return
		}
		lineData := bytes.TrimRight(line, "\n")

		var event map[string]any
		if jsonErr := json.Unmarshal(lineData, &event); jsonErr != nil {
			err = fmt.Errorf("corrupt journal record: %w", jsonErr)
			return
		}
		v, _ := event["v"].(float64)
		seq, _ := event["seq"].(float64)
		op, _ := event["op"].(string)
		if int(v) != 1 || int(seq) != revision+1 || deleted {
			err = fmt.Errorf("invalid event order at seq %d", int(seq))
			return
		}
		switch op {
		case "delete":
			deleted = true
			data = make(map[string]any)
		case "patch":
			if set, ok := event["set"].(map[string]any); ok {
				for k, val := range set {
					data[k] = val
				}
			}
			if unset, ok := event["unset"].([]any); ok {
				for _, k := range unset {
					if ks, ok := k.(string); ok {
						delete(data, ks)
					}
				}
			}
			if msgPatch, ok := event["messages"].(map[string]any); ok {
				fromF, _ := msgPatch["from"].(float64)
				from := int(fromF)
				items, _ := msgPatch["items"].([]any)
				messages, _ := data["messages"].([]any)
				if from < 0 || from > len(messages) {
					err = fmt.Errorf("invalid message suffix")
					return
				}
				merged := make([]any, from, from+len(items))
				copy(merged, messages[:from])
				data["messages"] = append(merged, items...)
			}
		default:
			err = fmt.Errorf("unknown operation: %s", op)
			return
		}
		revision = int(seq)
		committed += int64(len(line))
		if readErr != nil {
			return
		}
	}
}

func appendEvent(f *os.File, event map[string]any, committed int64) error {
	// Truncate any incomplete tail before appending.
	if err := f.Truncate(committed); err != nil {
		return err
	}
	if _, err := f.Seek(0, io.SeekEnd); err != nil {
		return err
	}
	encoded, err := json.Marshal(event)
	if err != nil {
		return err
	}
	encoded = append(encoded, '\n')
	if _, err := f.Write(encoded); err != nil {
		return err
	}
	return durable(f)
}

func createPatch(old, new map[string]any, revision int) map[string]any {
	event := map[string]any{
		"v":   1,
		"seq": revision + 1,
		"op":  "patch",
		"at":  float64(time.Now().UnixNano()) / 1e9,
	}
	var changed map[string]any
	var removed []string
	for k, v := range new {
		if k == "messages" {
			continue
		}
		if !jsonEqual(old[k], v) {
			if changed == nil {
				changed = make(map[string]any)
			}
			changed[k] = v
		}
	}
	for k := range old {
		if k == "messages" {
			continue
		}
		if _, ok := new[k]; !ok {
			removed = append(removed, k)
		}
	}
	if changed != nil {
		event["set"] = changed
	}
	if len(removed) > 0 {
		event["unset"] = removed
	}

	before, _ := old["messages"].([]any)
	after, _ := new["messages"].([]any)
	_, newHasMessages := new["messages"]
	_, oldHasMessages := old["messages"]
	prefix := 0
	for prefix < len(before) && prefix < len(after) && jsonEqual(before[prefix], after[prefix]) {
		prefix++
	}
	if prefix != len(before) || prefix != len(after) || (newHasMessages && !oldHasMessages) {
		event["messages"] = map[string]any{"from": prefix, "items": after[prefix:]}
	}
	return event
}

func durable(f *os.File) error {
	if err := f.Sync(); err != nil {
		return err
	}
	dir, err := os.Open(filepath.Dir(f.Name()))
	if err != nil {
		return err
	}
	defer dir.Close()
	return dir.Sync()
}

// --- file locking ---

type lockedFile struct {
	*os.File
}

func openLocked(path string, exclusive, blocking bool) (*lockedFile, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0600)
	if err != nil {
		return nil, err
	}
	if err := lockFile(f, exclusive); err != nil {
		if !blocking {
			f.Close()
			return nil, fmt.Errorf("conversation is working in another process")
		}
		f.Close()
		return nil, err
	}
	return &lockedFile{f}, nil
}

func lockFile(f *os.File, exclusive bool) error {
	how := syscall.LOCK_SH
	if exclusive {
		how = syscall.LOCK_EX
	}
	return syscall.Flock(int(f.Fd()), how|syscall.LOCK_NB)
}

// --- validation ---

func validateChat(chat map[string]any) error {
	for _, field := range []string{"key", "cwd", "label", "agent"} {
		if _, ok := chat[field].(string); !ok {
			return fmt.Errorf("invalid conversation %s", field)
		}
	}
	key, _ := chat["key"].(string)
	agent, _ := chat["agent"].(string)
	if !validKey.MatchString(key) || (agent != "codex" && agent != "claude") {
		return fmt.Errorf("invalid conversation identity")
	}
	switch chat["created"].(type) {
	case float64, int, int64:
	default:
		return fmt.Errorf("invalid conversation history: created")
	}
	messages, ok := chat["messages"].([]any)
	if !ok {
		return fmt.Errorf("invalid conversation history: messages")
	}
	started, _ := chat["started"].(bool)
	if started {
		if _, ok := chat["id"].(string); !ok {
			return fmt.Errorf("missing agent session ID")
		}
	}
	for _, m := range messages {
		msg, ok := m.(map[string]any)
		if !ok {
			return fmt.Errorf("invalid message")
		}
		if _, ok := msg["role"].(string); !ok {
			return fmt.Errorf("invalid message role")
		}
		if text, exists := msg["text"]; exists && text != nil {
			if _, ok := text.(string); !ok {
				return fmt.Errorf("invalid message text")
			}
		}
	}
	if src, ok := chat["source"]; ok && src != nil {
		source, ok := src.(map[string]any)
		if !ok {
			return fmt.Errorf("invalid source range")
		}
		path, _ := source["path"].(string)
		l1f, _ := source["l1"].(float64)
		l2f, _ := source["l2"].(float64)
		l1, l2 := int(l1f), int(l2f)
		if path == "" || l1 < 1 || l1 > l2 {
			return fmt.Errorf("invalid source range")
		}
	}
	return nil
}

// --- utilities ---

func cloneMap(m map[string]any) map[string]any {
	out := make(map[string]any, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}

func jsonEqual(a, b any) bool {
	aj, _ := json.Marshal(a)
	bj, _ := json.Marshal(b)
	return bytes.Equal(aj, bj)
}

func mapsEqual(a, b map[string]any) bool {
	aj, _ := json.Marshal(a)
	bj, _ := json.Marshal(b)
	return bytes.Equal(aj, bj)
}

func (s *Store) indexWarning() string {
	_, err := s.Search("")
	if err != nil {
		return "conversation saved; search index needs rebuilding: " + err.Error()
	}
	return ""
}

// clampActivity trims and shortens an activity string to 160 chars.
func clampActivity(s string) string {
	// collapse whitespace
	fields := make([]byte, 0, len(s))
	prev := false
	for i := 0; i < len(s); i++ {
		if s[i] == ' ' || s[i] == '\t' || s[i] == '\n' {
			if !prev {
				fields = append(fields, ' ')
				prev = true
			}
		} else {
			fields = append(fields, s[i])
			prev = false
		}
	}
	result := string(bytes.TrimSpace(fields))
	runes := []rune(result)
	if len(runes) > 160 {
		runes = runes[:160]
	}
	return string(runes)
}

// floatCreated extracts the created timestamp for sorting.
func floatCreated(chat map[string]any) float64 {
	switch v := chat["created"].(type) {
	case float64:
		return v
	case int:
		return float64(v)
	}
	return math.MaxFloat64
}
