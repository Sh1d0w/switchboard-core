package cli

import (
	"encoding/json"
	"flag"
	"fmt"
	"net/url"
	"strconv"
	"strings"
	"time"
)

func modelsCmd(args []string) error {
	fs := flag.NewFlagSet("models", flag.ContinueOnError)
	test := fs.String("test", "", "model id to test")
	resolve := fs.String("resolve", "", "a model name, resolved as spawn_agent does")
	if _, err := parse(fs, args); err != nil {
		return err
	}
	if *resolve != "" {
		var m map[string]any
		if err := call("GET", "/models/resolve?q="+url.QueryEscape(*resolve), nil, &m); err != nil {
			return err
		}
		fmt.Fprintln(cmdOut, m["id"])
		return nil
	}
	if *test != "" {
		fmt.Fprintln(cmdOut, "testing", *test, "(tool calls ×3, vision with a known-answer image)…")
		var m map[string]any
		if err := call("POST", "/models/test", map[string]string{"id": *test}, &m); err != nil {
			return err
		}
		printJSON(m)
		return nil
	}
	var ms []map[string]any
	if err := call("GET", "/models", nil, &ms); err != nil {
		return err
	}
	for _, m := range ms {
		c, _ := json.Marshal(m["caps"])
		state := ""
		if m["testing"] == true {
			state = "  (testing)"
		} else if m["untested"] == true {
			state = "  (untested: text-only until tested)"
		}
		fmt.Fprintf(cmdOut, "%-40v %s%s\n", m["id"], c, state)
	}
	return nil
}

func providerCmd(args []string) error {
	if err := flaglessSub("provider", &args, "list", "rm", "enable"); err != nil {
		return err
	}
	if len(args) == 0 {
		return usagef("usage: swbctl provider add|list|rm|enable")
	}
	switch args[0] {
	case "add":
		fs := flag.NewFlagSet("provider", flag.ContinueOnError)
		key := fs.String("key", "", "the API key (lands in your shell history: leave it out to be asked, or use --key-stdin)")
		keyStdin := fs.Bool("key-stdin", false, "read the API key as one line from stdin")
		kind := fs.String("kind", "", "openai-compatible (default), anthropic, openai, google, openrouter, or claude-subscription (the key is the token `claude setup-token` prints)")
		pos, err := parse(fs, args[1:])
		if err != nil {
			return err
		}
		if err := need(pos, 1, "provider add <name> [<base-url>] [--kind KIND] [--key-stdin]"); err != nil {
			return err
		}
		base := ""
		if len(pos) > 1 {
			base = pos[1]
		}
		// (no key and no terminal to ask on: none, as a self-hosted endpoint may need none)
		apiKey, _, err := secretArg("--key", *key, *keyStdin, "API key for "+pos[0]+" (empty: none): ")
		if err != nil {
			return err
		}
		if apiKey == "" && (*key != "" || *keyStdin) {
			return usagef("the key is empty (a provider without a key needs no --key-stdin)")
		}
		var r map[string]any
		if err := call("POST", "/providers", map[string]string{"name": pos[0], "kind": *kind, "base_url": base, "api_key": apiKey}, &r); err != nil {
			return err
		}
		p := r["provider"].(map[string]any)
		fmt.Fprintf(cmdOut, "provider %v added\n", p["id"])
		if w, ok := r["warning"]; ok {
			fmt.Fprintln(cmdOut, "warning:", w)
		}
		for _, m := range r["models"].([]any) {
			fmt.Fprintf(cmdOut, "  model %v\n", m.(map[string]any)["id"])
		}
		return nil
	case "list":
		var ps []map[string]any
		if err := call("GET", "/providers", nil, &ps); err != nil {
			return err
		}
		for _, p := range ps {
			ends := ""
			if ms, ok := p["expires"].(float64); ok && ms > 0 { // (a Claude subscription's token)
				ends = "  expires=" + time.UnixMilli(int64(ms)).Format("2006-01-02")
			}
			fmt.Fprintf(cmdOut, "%v  %v  %v  key=%v%s\n", p["id"], p["name"], p["base_url"], p["has_key"], ends)
		}
		return nil
	case "rm":
		if err := need(args, 2, "provider rm <id>"); err != nil {
			return err
		}
		return call("DELETE", "/providers/"+args[1], nil, nil)
	case "enable": // the catalog models an OpenRouter provider offers as models
		if err := need(args, 2, "provider enable <id> <model>..."); err != nil {
			return err
		}
		var ms []map[string]any
		if err := call("PUT", "/providers/"+args[1]+"/models", map[string]any{"enabled": args[2:]}, &ms); err != nil {
			return err
		}
		for _, m := range ms {
			fmt.Fprintf(cmdOut, "  model %v\n", m["id"])
		}
		return nil
	}
	return usagef("unknown provider command %q", args[0])
}

// advisorCmd shows or sets the server's default advisor model.
func advisorCmd(args []string) error {
	if err := noFlagsIn("advisor", &args); err != nil {
		return err
	}
	var out map[string]string
	switch {
	case len(args) == 0:
		if err := call("GET", "/settings/advisor", nil, &out); err != nil {
			return err
		}
	case args[0] == "off":
		if err := call("PUT", "/settings/advisor", map[string]string{"model": ""}, &out); err != nil {
			return err
		}
	case args[0] == "set" && len(args) == 2:
		if err := call("PUT", "/settings/advisor", map[string]string{"model": args[1]}, &out); err != nil {
			return err
		}
	default:
		return usagef("usage: swbctl advisor [set <model-id> | off]")
	}
	if out["model"] == "" {
		fmt.Fprintln(cmdOut, "advisor: none (projects can still choose one)")
	} else {
		fmt.Fprintln(cmdOut, "advisor:", out["model"])
	}
	return nil
}

// uploadsCmd shows or sets the largest file, and the most files of one message together, the
// server takes from the apps (and a file an agent sends out of its container).
func uploadsCmd(args []string) error {
	fs := flag.NewFlagSet("uploads", flag.ContinueOnError)
	maxFile := fs.String("max-file", "", "")
	maxMessage := fs.String("max-message", "", "")
	pos, err := parse(fs, args)
	if err != nil {
		return err
	}
	var out struct {
		MaxFile    int64 `json:"max_file"`
		MaxMessage int64 `json:"max_message"`
		MaxFiles   int   `json:"max_files"`
	}
	switch {
	case len(pos) == 0 && *maxFile == "" && *maxMessage == "":
		if err := call("GET", "/settings/uploads", nil, &out); err != nil {
			return err
		}
	case len(pos) == 1 && pos[0] == "set" && (*maxFile != "" || *maxMessage != ""):
		req := map[string]int64{}
		for name, v := range map[string]string{"max_file": *maxFile, "max_message": *maxMessage} {
			if v == "" {
				continue
			}
			n, err := parseByteSize(v)
			if err != nil {
				return usagef("swbctl uploads: %v", err)
			}
			req[name] = n
		}
		if err := call("PUT", "/settings/uploads", req, &out); err != nil {
			return err
		}
	default:
		return usagef("usage: swbctl uploads [set [--max-file SIZE] [--max-message SIZE]]   (SIZE: bytes, or 500MB, 4GB)")
	}
	fmt.Fprintf(cmdOut, "a file: at most %s\na message: at most %d files, %s together\n", byteSize(out.MaxFile), out.MaxFiles, byteSize(out.MaxMessage))
	return nil
}

// parseByteSize reads a size: bytes, or a number with MB, GB or TB (binary: 1 GB = 1024 MB),
// also written MiB, GiB and TiB (what the docs and the API's limits say: "1 GiB to 64 TiB").
func parseByteSize(s string) (int64, error) {
	t := strings.ToUpper(strings.TrimSpace(s))
	mul := int64(1)
	for _, u := range []struct {
		suffix string
		mul    int64
	}{{"TIB", 1 << 40}, {"GIB", 1 << 30}, {"MIB", 1 << 20}, {"TB", 1 << 40}, {"GB", 1 << 30}, {"MB", 1 << 20},
		{"T", 1 << 40}, {"G", 1 << 30}, {"M", 1 << 20}, {"B", 1}} {
		if v, ok := strings.CutSuffix(t, u.suffix); ok {
			t, mul = strings.TrimSpace(v), u.mul
			break
		}
	}
	f, err := strconv.ParseFloat(t, 64)
	if err != nil || f <= 0 || f*float64(mul) > 1<<50 {
		return 0, fmt.Errorf("%q is no size (bytes, or 500MB, 4GB, 1GiB)", s)
	}
	return int64(f * float64(mul)), nil
}

// byteSize says a size in GB or MB.
func byteSize(n int64) string {
	if n >= 1<<30 {
		return strings.TrimSuffix(strings.TrimRight(fmt.Sprintf("%.2f", float64(n)/(1<<30)), "0"), ".") + " GB"
	}
	return strings.TrimSuffix(strings.TrimRight(fmt.Sprintf("%.2f", float64(n)/(1<<20)), "0"), ".") + " MB"
}
