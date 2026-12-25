package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"path"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const (
	skillsExtensionID    = "io.modelcontextprotocol/skills"
	modernSkillsProtocol = "2026-07-28"
	legacySkillsProtocol = "2025-11-25"
	skillsVersionKey     = "io.modelcontextprotocol/protocolVersion"
)

func skillsCapabilities() *mcp.ServerCapabilities {
	return &mcp.ServerCapabilities{
		Prompts:    &mcp.PromptCapabilities{},
		Extensions: map[string]any{skillsExtensionID: map[string]any{"directoryRead": true}},
	}
}

type skillWireEntry struct {
	URI         string          `json:"uri"`
	Category    string          `json:"category,omitempty"`
	Layer       string          `json:"layer,omitempty"`
	Domain      string          `json:"domain,omitempty"`
	Tier        string          `json:"tier,omitempty"`
	Version     string          `json:"version,omitempty"`
	Frontmatter map[string]any  `json:"frontmatter"`
	Resources   []skillWireFile `json:"resources"`
}

type skillWireFile struct {
	URI    string `json:"uri"`
	Digest string `json:"digest"`
	Size   int    `json:"size"`
}

func skillWire(entry SkillEntry) skillWireEntry {
	out := skillWireEntry{
		URI:         entry.URI,
		Category:    entry.Category,
		Layer:       entry.Layer,
		Domain:      entry.Domain,
		Tier:        entry.Tier,
		Version:     entry.Version,
		Frontmatter: entry.Frontmatter,
		Resources:   make([]skillWireFile, len(entry.Resources)),
	}
	for i, file := range entry.Resources {
		out.Resources[i] = skillWireFile{file.URI, file.Digest, file.Size}
	}
	return out
}

func (c *skillsCatalog) Register(srv *mcp.Server, serverName ...string) {
	name := "remote-linux"
	if len(serverName) > 0 && serverName[0] != "" {
		name = serverName[0]
	}
	mcp.AddTool(srv, &mcp.Tool{
		Name:        "find_skills",
		Description: "Search or browse the full Agent Skills catalog (including on-demand skills and category README guides) by keywords and optional domain, category (e.g. deploy, inference, eval), or layer (e.g. infra, methodology, benchmark); returns at most 5 matches plus category overview URIs for read_resource",
	}, func(_ context.Context, _ *mcp.CallToolRequest, args findSkillsArgs) (*mcp.CallToolResult, any, error) {
		resp := c.FindSkillsFiltered(args)
		raw, err := json.MarshalIndent(resp, "", "  ")
		if err != nil {
			return nil, nil, err
		}
		return textResult(string(raw)), nil, nil
	})

	srv.AddResourceTemplate(&mcp.ResourceTemplate{
		URITemplate: "skill://{+path}", Name: "skill-file",
		Description: "Read a file belonging to a skill published by this server.",
		MIMEType:    "text/markdown",
	}, func(_ context.Context, request *mcp.ReadResourceRequest) (*mcp.ReadResourceResult, error) {
		uri := request.Params.URI
		file, raw, err := c.Read(uri)
		if err != nil {
			return nil, &jsonrpc.Error{Code: mcp.CodeResourceNotFound, Message: "skill resource is unavailable"}
		}
		response := &mcp.ResourceContents{URI: uri, MIMEType: file.MIMEType}
		if textualSkillMIME(file.MIMEType) {
			if !utf8.Valid(raw) {
				return nil, &jsonrpc.Error{Code: jsonrpc.CodeInvalidParams, Message: "skill text resource must be valid UTF-8"}
			}
			response.Text = string(raw)
		} else {
			response.Blob = raw
		}
		return &mcp.ReadResourceResult{Contents: []*mcp.ResourceContents{response}}, nil
	})

	srv.AddReceivingMiddleware(func(next mcp.MethodHandler) mcp.MethodHandler {
		return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
			switch method {
			case "initialize":
				base, err := next(ctx, method, req)
				if err != nil {
					return nil, err
				}
				if result, ok := base.(*mcp.InitializeResult); ok {
					result.Instructions = c.Instructions(name)
				}
				return base, nil
			case "server/discover":
				base, err := next(ctx, method, req)
				if err != nil {
					return nil, err
				}
				if result, ok := base.(*mcp.DiscoverResult); ok {
					result.Instructions = c.Instructions(name)
				}
				return base, nil
			case "resources/list":
				base, err := next(ctx, method, req)
				if err != nil {
					return nil, err
				}
				result := base.(*mcp.ListResourcesResult)
				seen := make(map[string]bool, len(result.Resources))
				for _, resource := range result.Resources {
					seen[resource.URI] = true
				}
				entries, categories, _, settings := c.ListFull()
				coreOnly := settings.tieredCoreOnly()
				visibleCats := map[string]bool{}
				for _, entry := range entries {
					if coreOnly && entry.Tier != "core" {
						continue
					}
					if entry.Category != "" {
						visibleCats[entry.Category] = true
					}
					for _, file := range entry.Resources {
						if seen[file.URI] {
							continue
						}
						seen[file.URI] = true
						resName, desc := file.RelativePath, "Agent Skill file for "+entry.Name
						if file.RelativePath == skillManifest {
							resName, desc = entry.Name, entry.Description
						}
						result.Resources = append(result.Resources, &mcp.Resource{URI: file.URI, Name: resName, Description: desc, MIMEType: file.MIMEType})
					}
				}
				for _, cat := range categories {
					if cat.OverviewURI == "" || seen[cat.OverviewURI] || !visibleCats[cat.Category] {
						continue
					}
					seen[cat.OverviewURI] = true
					desc := "类目总览 (" + cat.Category + ")"
					if cat.Summary != "" {
						desc += ": " + cat.Summary
					}
					result.Resources = append(result.Resources, &mcp.Resource{
						URI:         cat.OverviewURI,
						Name:        cat.Category + "/README.md",
						Description: desc,
						MIMEType:    "text/markdown",
					})
				}
				return result, nil
			case "prompts/list":
				base, err := next(ctx, method, req)
				if err != nil {
					return nil, err
				}
				result := base.(*mcp.ListPromptsResult)
				seen := make(map[string]bool, len(result.Prompts))
				for _, prompt := range result.Prompts {
					seen[prompt.Name] = true
				}
				entries, _, settings := c.ListWithConflicts()
				coreOnly := settings.tieredCoreOnly()
				for _, entry := range entries {
					if coreOnly && entry.Tier != "core" {
						continue
					}
					if seen[entry.Name] {
						continue
					}
					seen[entry.Name] = true
					var args []*mcp.PromptArgument
					if templates := skillTemplates(entry); len(templates) > 0 {
						args = []*mcp.PromptArgument{{
							Name:        "template",
							Required:    false,
							Description: "可选子模板：" + strings.Join(templates, ", "),
						}}
					}
					result.Prompts = append(result.Prompts, &mcp.Prompt{
						Name:        entry.Name,
						Description: entry.Description,
						Arguments:   args,
					})
				}
				return result, nil
			case "prompts/get":
				base, err := next(ctx, method, req)
				if err == nil {
					return base, nil
				}
				params, ok := req.GetParams().(*mcp.GetPromptParams)
				if !ok || params == nil {
					return nil, err
				}
				var matched *SkillEntry
				for _, entry := range c.List() {
					if entry.Name == params.Name {
						copied := entry
						matched = &copied
						break
					}
				}
				if matched == nil {
					return nil, err
				}
				template := ""
				if params.Arguments != nil {
					template = params.Arguments["template"]
				}
				templates := skillTemplates(*matched)
				if template != "" && !slices.Contains(templates, template) {
					available := "（无）"
					if len(templates) > 0 {
						available = strings.Join(templates, ", ")
					}
					return nil, &jsonrpc.Error{
						Code:    jsonrpc.CodeInvalidParams,
						Message: fmt.Sprintf("skill %q 没有子模板 %q；可选：%s", matched.Name, template, available),
					}
				}
				dirRel := matched.relative
				if template != "" {
					dirRel = path.Join(matched.relative, "examples", template)
				}
				dirURI := skillURI(dirRel)
				_, data, readErr := c.Read(dirURI + "/" + skillManifest)
				if readErr != nil {
					return nil, &jsonrpc.Error{Code: jsonrpc.CodeInvalidParams, Message: readErr.Error()}
				}
				hint := fmt.Sprintf("本 skill 的附属文件（references/ 等）用 ReadMcpResourceTool(server=%q, uri=\"%s/<相对路径>\") 读取。", name, dirURI)
				return &mcp.GetPromptResult{
					Description: matched.Description,
					Messages: []*mcp.PromptMessage{{
						Role:    "user",
						Content: &mcp.TextContent{Text: hint + "\n\n" + markdownBody(data)},
					}},
				}, nil
			default:
				return next(ctx, method, req)
			}
		}
	})
}

func textualSkillMIME(kind string) bool {
	switch kind {
	case "application/json", "application/xml", "application/toml", "application/javascript":
		return true
	}
	return strings.HasPrefix(kind, "text/") || strings.HasSuffix(kind, "+json") || strings.HasSuffix(kind, "+xml")
}

type skillRPC struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params"`
}

type skillRPCParams struct {
	URI    string                     `json:"uri"`
	Cursor *string                    `json:"cursor"`
	Meta   map[string]json.RawMessage `json:"_meta"`
}

type skillRPCError struct {
	Code    int64  `json:"code"`
	Message string `json:"message"`
}

func isSkillsMethod(method string) bool {
	switch method {
	case "skills/list", "skills/get", "resources/directory/read":
		return true
	}
	return false
}

// Wrap only handles the three extension methods. The pinned SDK handles base
// methods and owns session negotiation, resources/read, and resources/list.
func (c *skillsCatalog) Wrap(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		method := r.Header.Get("Mcp-Method")
		if r.Method != http.MethodPost || method != "" && !isSkillsMethod(method) {
			next.ServeHTTP(w, r)
			return
		}
		body, err := io.ReadAll(r.Body)
		if err != nil {
			var overLimit *http.MaxBytesError
			if errors.As(err, &overLimit) {
				http.Error(w, "MCP request body exceeds the limit", http.StatusRequestEntityTooLarge)
			} else {
				http.Error(w, "cannot read MCP request", http.StatusBadRequest)
			}
			return
		}
		_ = r.Body.Close()
		r.Body = io.NopCloser(bytes.NewReader(body))
		var request skillRPC
		if json.Unmarshal(body, &request) != nil || !isSkillsMethod(request.Method) {
			next.ServeHTTP(w, r)
			return
		}
		contentType, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
		if contentType != "application/json" || request.JSONRPC != "2.0" {
			http.Error(w, "invalid MCP extension request", http.StatusBadRequest)
			return
		}
		accept := r.Header.Get("Accept")
		if !strings.Contains(accept, "application/json") && !strings.Contains(accept, "*/*") {
			http.Error(w, "MCP extension requires an application/json response", http.StatusNotAcceptable)
			return
		}
		// Like other MCP requests, notifications receive a transport acknowledgement.
		if len(request.ID) == 0 {
			w.WriteHeader(http.StatusAccepted)
			return
		}
		var params skillRPCParams
		if len(request.Params) != 0 {
			if err := json.Unmarshal(request.Params, &params); err != nil {
				writeSkillRPC(w, request.ID, nil, invalidSkillParams("invalid extension parameters"))
				return
			}
		}
		headerVersion := r.Header.Get("Mcp-Protocol-Version")
		var metaVersion string
		if raw, ok := params.Meta[skillsVersionKey]; ok && json.Unmarshal(raw, &metaVersion) != nil {
			http.Error(w, "invalid MCP version metadata", http.StatusBadRequest)
			return
		}
		modern := headerVersion == modernSkillsProtocol || metaVersion != ""
		if modern {
			if metaVersion != modernSkillsProtocol || headerVersion != modernSkillsProtocol || method != request.Method {
				http.Error(w, "inconsistent MCP extension protocol metadata", http.StatusBadRequest)
				return
			}
		} else if headerVersion != "" && headerVersion != legacySkillsProtocol {
			http.Error(w, "unsupported MCP extension protocol", http.StatusBadRequest)
			return
		}
		result, rpcErr := c.extensionResult(request.Method, params, modern)
		writeSkillRPC(w, request.ID, result, rpcErr)
	})
}

func writeSkillRPC(w http.ResponseWriter, id json.RawMessage, result map[string]any, failure *skillRPCError) {
	w.Header().Set("Content-Type", "application/json")
	response := map[string]any{"jsonrpc": "2.0", "id": id}
	if failure != nil {
		response["error"] = failure
	} else {
		response["result"] = result
	}
	_ = json.NewEncoder(w).Encode(response)
}

func invalidSkillParams(message string) *skillRPCError {
	return &skillRPCError{Code: jsonrpc.CodeInvalidParams, Message: message}
}

func (c *skillsCatalog) extensionResult(method string, params skillRPCParams, modern bool) (map[string]any, *skillRPCError) {
	c.mu.Lock()
	defer c.mu.Unlock()
	config := c.current()
	entries, categories, _ := c.scanFull(config)
	result := map[string]any{}
	if modern {
		ttl, scope := config.cacheInfo()
		result["resultType"], result["ttlMs"], result["cacheScope"] = "complete", ttl, scope
	}

	switch method {
	case "skills/list":
		start, end, err := pageSkillResources(params.Cursor, len(entries), config.pageSize())
		if err != nil {
			return nil, invalidSkillParams(err.Error())
		}
		items := make([]skillWireEntry, 0, end-start)
		for _, entry := range entries[start:end] {
			items = append(items, skillWire(entry))
		}
		result["skills"] = items
		if end < len(entries) {
			result["nextCursor"] = strconv.Itoa(end)
		}
	case "skills/get":
		parts, valid := skillURIParts(params.URI)
		if !valid || len(parts) < 2 || parts[len(parts)-1] != skillManifest {
			return nil, invalidSkillParams("expected a skill URI ending in /SKILL.md")
		}
		for _, entry := range entries {
			if entry.URI == params.URI {
				result["skill"] = skillWire(entry)
				return result, nil
			}
		}
		return nil, invalidSkillParams("no skill is served at that URI")
	case "resources/directory/read":
		children, found := skillDirectory(entries, categories, params.URI)
		if !found {
			return nil, invalidSkillParams("URI is not a skill directory resource")
		}
		start, end, err := pageSkillResources(params.Cursor, len(children), config.pageSize())
		if err != nil {
			return nil, invalidSkillParams(err.Error())
		}
		result["resources"] = append(make([]skillDirectoryResource, 0, end-start), children[start:end]...)
		if end < len(children) {
			result["nextCursor"] = strconv.Itoa(end)
		}
	default:
		return nil, &skillRPCError{Code: jsonrpc.CodeMethodNotFound, Message: "unknown extension method"}
	}
	return result, nil
}

func pageSkillResources(cursor *string, total, size int) (start, end int, err error) {
	if cursor != nil {
		if *cursor == "" || strings.IndexFunc(*cursor, func(r rune) bool { return r < '0' || r > '9' }) >= 0 {
			return 0, 0, errors.New("invalid cursor")
		}
		start, err = strconv.Atoi(*cursor)
		if err != nil || start >= max(1, total) {
			return 0, 0, fmt.Errorf("invalid cursor %q", *cursor)
		}
	}
	return start, start + min(size, total-start), nil
}

func skillDirectory(entries []SkillEntry, categories []SkillCategory, uri string) ([]skillDirectoryResource, bool) {
	parts, valid := skillURIParts(uri)
	if !valid {
		return nil, false
	}
	dir := strings.Join(parts, "/")
	var longest int
	var closest *SkillEntry
	for i := range entries {
		entry := &entries[i]
		if (dir == entry.relative || strings.HasPrefix(dir, entry.relative+"/")) && len(entry.relative) > longest {
			closest, longest = entry, len(entry.relative)
		}
	}
	if closest != nil {
		relative := strings.TrimPrefix(dir, closest.relative)
		relative = strings.TrimPrefix(relative, "/")
		if relative == "" {
			relative = "."
		}
		children, exists := closest.dirs[relative]
		return children, exists
	}
	// Support reading category directories (e.g. skill://inference -> README.md + child skill dirs).
	dirLower := strings.ToLower(dir)
	var children []skillDirectoryResource
	for _, cat := range categories {
		if strings.ToLower(cat.Category) == dirLower && cat.OverviewURI != "" {
			desc := "类目总览 (" + cat.Category + ")"
			if cat.Summary != "" {
				desc += ": " + cat.Summary
			}
			children = append(children, skillDirectoryResource{
				URI:         cat.OverviewURI,
				Name:        "README.md",
				MIMEType:    "text/markdown",
				Description: desc,
			})
			break
		}
	}
	prefix := dir + "/"
	seenDir := map[string]bool{}
	for _, entry := range entries {
		if !strings.HasPrefix(entry.relative, prefix) {
			continue
		}
		rest := strings.TrimPrefix(entry.relative, prefix)
		childName := rest
		if idx := strings.IndexByte(rest, '/'); idx >= 0 {
			childName = rest[:idx]
		}
		childRel := prefix + childName
		if seenDir[childRel] {
			continue
		}
		seenDir[childRel] = true
		desc := ""
		if childRel == entry.relative {
			if entry.Layer != "" {
				desc = "[" + entry.Layer + "] " + compactSkillText(entry.Description, 100)
			} else {
				desc = compactSkillText(entry.Description, 100)
			}
		}
		children = append(children, skillDirectoryResource{
			URI:         skillURI(childRel),
			Name:        childName,
			MIMEType:    "inode/directory",
			Description: desc,
		})
	}
	if len(children) == 0 {
		return nil, false
	}
	slices.SortFunc(children, func(a, b skillDirectoryResource) int {
		if a.Name == "README.md" && b.Name != "README.md" {
			return -1
		}
		if b.Name == "README.md" && a.Name != "README.md" {
			return 1
		}
		return strings.Compare(a.Name, b.Name)
	})
	return children, true
}
