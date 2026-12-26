package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"os"
)

func main() {
	root := flag.String("root", "", "storage root directory")
	flag.Parse()
	if *root == "" {
		fmt.Fprintln(os.Stderr, "ask-store: --root is required")
		os.Exit(1)
	}

	store := &Store{Root: *root}

	var request map[string]json.RawMessage
	if err := json.NewDecoder(os.Stdin).Decode(&request); err != nil {
		writeError(fmt.Errorf("invalid request: %w", err))
		return
	}

	var op string
	if err := json.Unmarshal(request["op"], &op); err != nil {
		writeError(fmt.Errorf("missing op: %w", err))
		return
	}

	encode := json.NewEncoder(os.Stdout)
	emit := func(v map[string]any) {
		encode.Encode(v)
	}

	switch op {
	case "run":
		var chat map[string]any
		if err := jsonField(request, "chat", &chat); err != nil {
			writeError(err)
			return
		}
		var revision int
		jsonField(request, "revision", &revision)
		var mode, prompt string
		jsonField(request, "mode", &mode)
		jsonField(request, "prompt", &prompt)
		store.RunTurn(chat, revision, mode, prompt, emit)

	case "default":
		var agent *string
		if raw, ok := request["agent"]; ok {
			var s string
			if err := json.Unmarshal(raw, &s); err == nil {
				agent = &s
			}
		}
		result, err := store.Preference(agent)
		if err != nil {
			writeError(err)
			return
		}
		writeOK(result)

	case "save":
		var chat map[string]any
		if err := jsonField(request, "chat", &chat); err != nil {
			writeError(err)
			return
		}
		var revision int
		jsonField(request, "revision", &revision)
		result, err := store.Save(chat, revision)
		if err != nil {
			writeError(err)
			return
		}
		writeOK(result)

	case "delete":
		var cwd, key string
		var revision int
		jsonField(request, "cwd", &cwd)
		jsonField(request, "key", &key)
		jsonField(request, "revision", &revision)
		result, err := store.Delete(cwd, key, revision)
		if err != nil {
			writeError(err)
			return
		}
		writeOK(result)

	case "load":
		var cwd string
		jsonField(request, "cwd", &cwd)
		result, err := store.Load(cwd)
		if err != nil {
			writeError(err)
			return
		}
		writeOK(result)

	case "get":
		var cwd, key string
		jsonField(request, "cwd", &cwd)
		jsonField(request, "key", &key)
		result, err := store.Get(cwd, key)
		if err != nil {
			writeError(err)
			return
		}
		writeOK(result)

	case "search":
		var query string
		jsonField(request, "query", &query)
		result, err := store.Search(query)
		if err != nil {
			writeError(err)
			return
		}
		writeOK(result)

	case "rebuild":
		result, err := store.Rebuild()
		if err != nil {
			writeError(err)
			return
		}
		writeOK(result)

	default:
		writeError(fmt.Errorf("unknown storage operation: %s", op))
	}
}

func writeOK(result any) {
	json.NewEncoder(os.Stdout).Encode(map[string]any{"ok": true, "result": result})
}

func writeError(err error) {
	json.NewEncoder(os.Stdout).Encode(map[string]any{"ok": false, "error": err.Error()})
	os.Exit(1)
}

func jsonField(request map[string]json.RawMessage, field string, dst any) error {
	raw, ok := request[field]
	if !ok {
		return nil
	}
	return json.Unmarshal(raw, dst)
}
