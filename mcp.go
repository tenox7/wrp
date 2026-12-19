package main

// MCP server (Model Context Protocol): an AI agent, such as Claude Code,
// uses WRP's browser with tools: navigate, search, read, click, type...
// -mcp stdio talks JSON-RPC on stdin and stdout ("claude mcp add wrp --
// wrp -mcp stdio"); -mcp http answers at /mcp on the -l address
// (Streamable HTTP, with JSON answers only). The tools are in mcptools.go.

import (
	"bufio"
	"bytes"
	"context"
	_ "embed"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
)

//go:embed mcp.json
var mcpToolsSrc string

//go:embed mcp.txt
var mcpInstr string

type mcpReq struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
}

type mcpResp struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  any             `json:"result,omitempty"`
	Error   *mcpErr         `json:"error,omitempty"`
}

type mcpErr struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

func mcpOn() bool { return *mcpMode != "" }

// a tool call that runs, by its request id: notifications/cancelled stops it
var mcpCalls = struct {
	sync.Mutex
	m map[string]context.CancelFunc
}{m: map[string]context.CancelFunc{}}

var (
	mcpToolsOnce sync.Once
	mcpToolsList []map[string]any
)

const mcpLookSchema = `{"type":"string","enum":["screenshot","text","both","none"],"description":"what comes back after it: a screenshot of the viewport, the page as text (as read gives it), both, or none (default: @DEF@)"}`

func mcpTools() []map[string]any {
	mcpToolsOnce.Do(func() {
		s := mcpToolsSrc
		s = strings.ReplaceAll(s, `"@LOOK@"`, strings.ReplaceAll(mcpLookSchema, "@DEF@", "screenshot"))
		s = strings.ReplaceAll(s, `"@LOOK_TEXT@"`, strings.ReplaceAll(mcpLookSchema, "@DEF@", "text"))
		s = strings.ReplaceAll(s, `"@LOOK_NONE@"`, strings.ReplaceAll(mcpLookSchema, "@DEF@", "none"))
		if err := json.Unmarshal([]byte(s), &mcpToolsList); err != nil {
			panic("mcp.json: " + err.Error())
		}
	})
	return mcpToolsList
}

// mcpHandle answers one message, nil for a notification. ctx ends the tool
// call (the http request went away).
func mcpHandle(ctx context.Context, req *mcpReq) *mcpResp {
	call := len(req.ID) > 0 && string(req.ID) != "null"
	ok := func(r any) *mcpResp {
		if !call {
			return nil
		}
		return &mcpResp{JSONRPC: "2.0", ID: req.ID, Result: r}
	}
	fail := func(code int, msg string) *mcpResp {
		if !call {
			return nil
		}
		return &mcpResp{JSONRPC: "2.0", ID: req.ID, Error: &mcpErr{code, msg}}
	}
	switch req.Method {
	case "initialize":
		var p struct {
			ProtocolVersion string `json:"protocolVersion"`
		}
		json.Unmarshal(req.Params, &p)
		pv := "2025-06-18"
		switch p.ProtocolVersion {
		case "2024-11-05", "2025-03-26", "2025-06-18":
			pv = p.ProtocolVersion
		}
		return ok(map[string]any{
			"protocolVersion": pv,
			"capabilities":    map[string]any{"tools": map[string]any{}},
			"serverInfo":      map[string]any{"name": "wrp", "version": version},
			"instructions":    mcpInstr,
		})
	case "notifications/initialized", "initialized":
		return nil
	case "notifications/cancelled":
		var p struct {
			RequestID json.RawMessage `json:"requestId"`
		}
		json.Unmarshal(req.Params, &p)
		mcpCalls.Lock()
		if c := mcpCalls.m[string(p.RequestID)]; c != nil {
			c()
		}
		mcpCalls.Unlock()
		return nil
	case "ping":
		return ok(map[string]any{})
	case "tools/list":
		return ok(map[string]any{"tools": mcpTools()})
	case "tools/call":
		var p struct {
			Name      string         `json:"name"`
			Arguments map[string]any `json:"arguments"`
		}
		if err := json.Unmarshal(req.Params, &p); err != nil {
			return fail(-32602, "invalid params")
		}
		if p.Arguments == nil {
			p.Arguments = map[string]any{}
		}
		cctx, cancel := context.WithCancel(ctx)
		key := string(req.ID)
		mcpCalls.Lock()
		mcpCalls.m[key] = cancel
		mcpCalls.Unlock()
		res := mcpCall(cctx, p.Name, p.Arguments)
		mcpCalls.Lock()
		delete(mcpCalls.m, key)
		mcpCalls.Unlock()
		cancel()
		return ok(res.content())
	default:
		return fail(-32601, "method not found: "+req.Method)
	}
}

// mcpStdio serves MCP on stdin and stdout until stdin closes. Each call runs
// on its own: the tools take turns on the browser (browserMu).
func mcpStdio() {
	out := bufio.NewWriter(os.Stdout)
	var outMu sync.Mutex
	send := func(r *mcpResp) {
		b, err := json.Marshal(r)
		if err != nil {
			b, _ = json.Marshal(&mcpResp{JSONRPC: "2.0", ID: r.ID, Error: &mcpErr{-32603, err.Error()}})
		}
		outMu.Lock()
		out.Write(b)
		out.WriteByte('\n')
		out.Flush()
		outMu.Unlock()
	}
	in := bufio.NewReaderSize(os.Stdin, 1<<20)
	var wg sync.WaitGroup
	for {
		line, err := in.ReadBytes('\n')
		if len(bytes.TrimSpace(line)) > 0 {
			var req mcpReq
			if json.Unmarshal(line, &req) != nil {
				send(&mcpResp{JSONRPC: "2.0", ID: json.RawMessage("null"), Error: &mcpErr{-32700, "parse error"}})
			} else {
				wg.Add(1)
				go func() {
					defer wg.Done()
					if r := mcpHandle(context.Background(), &req); r != nil {
						send(r)
					}
				}()
			}
		}
		if err != nil {
			break
		}
	}
	wg.Wait()
}

// mcpServer is /mcp for -mcp http: one JSON-RPC message a POST, the answer
// as JSON. A page on another site must not drive the browser (a request from
// it has its Origin): only the same host and localhost may.
func mcpServer(w http.ResponseWriter, r *http.Request) {
	if o := r.Header.Get("Origin"); o != "" && !mcpOriginOK(o, r.Host) {
		http.Error(w, "origin not allowed", http.StatusForbidden)
		return
	}
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", "POST")
		http.Error(w, "POST only", http.StatusMethodNotAllowed)
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, 8<<20))
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	var req mcpReq
	if err := json.Unmarshal(body, &req); err != nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		json.NewEncoder(w).Encode(&mcpResp{JSONRPC: "2.0", ID: json.RawMessage("null"), Error: &mcpErr{-32700, "parse error"}})
		return
	}
	resp := mcpHandle(r.Context(), &req)
	if resp == nil {
		w.WriteHeader(http.StatusAccepted)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(resp)
}

func mcpOriginOK(origin, host string) bool {
	u, err := url.Parse(origin)
	if err != nil {
		return false
	}
	if u.Host == host {
		return true
	}
	h := u.Hostname()
	if h == "localhost" {
		return true
	}
	ip := net.ParseIP(h)
	return ip != nil && ip.IsLoopback()
}

// mcpRes is a tool's answer: text and pictures (JPEG)
type mcpRes struct {
	text   []string
	images [][]byte
	isErr  bool
}

func (r *mcpRes) add(format string, args ...any) {
	r.text = append(r.text, fmt.Sprintf(format, args...))
}

func mcpFail(format string, args ...any) *mcpRes {
	return &mcpRes{text: []string{fmt.Sprintf(format, args...)}, isErr: true}
}

func (r *mcpRes) content() map[string]any {
	c := []map[string]any{}
	if len(r.text) > 0 {
		c = append(c, map[string]any{"type": "text", "text": strings.Join(r.text, "\n")})
	}
	for _, b := range r.images {
		c = append(c, map[string]any{"type": "image", "data": base64.StdEncoding.EncodeToString(b), "mimeType": "image/jpeg"})
	}
	m := map[string]any{"content": c}
	if r.isErr {
		m["isError"] = true
	}
	return m
}

// argument helpers: JSON numbers come as float64
func argStr(a map[string]any, k string) string {
	s, _ := a[k].(string)
	return s
}

func argNum(a map[string]any, k string, def float64) float64 {
	switch v := a[k].(type) {
	case float64:
		return v
	case string:
		var f float64
		if _, err := fmt.Sscan(v, &f); err == nil {
			return f
		}
	}
	return def
}

func argBool(a map[string]any, k string, def bool) bool {
	switch v := a[k].(type) {
	case bool:
		return v
	case string:
		return v == "true"
	}
	return def
}

func argHas(a map[string]any, k string) bool {
	v, ok := a[k]
	return ok && v != nil
}

func mcpLogf(format string, args ...any) {
	log.Printf("MCP: "+format, args...)
}
