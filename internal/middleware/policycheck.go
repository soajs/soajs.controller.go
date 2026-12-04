package middleware

// Policy check (EXPERIMENTAL: the configuration and the question can still change in a minor
// release), as soajs.controller mw/policyCheck.
//
// For the APIs the custom registry gateway.policyCheck marks, the gateway asks an external policy
// decision point before forwarding the call. The question is an OpenID AuthZEN Authorization API
// 1.0 access evaluation request (subject, action, resource, context), POSTed as JSON; the answer
// is {"decision": true|false, "context": {...}}:
//   - decision true: the call goes on (idempotency, traffic, cache, the service);
//   - decision false with context.pending {approvalId, retryAfter}: 428, code 183, Retry-After;
//     the client repeats the call with the header approval-id, sent as context.approvalId;
//   - decision false otherwise: 403, code 184, with context.reason_user as the message;
//   - a timeout, a network error, a status other than 200 or an answer that is none of these: per
//     onError, deny (503, code 185, the default) or allow.
//
// A service entry marks its apis ("METHOD /route" as declared), or every API of the service, GET
// included, when it has no list of apis. The match ignores case in static segments, a trailing
// slash and repeated slashes, so a path variant the service would still route is checked too.
//
// The secret comes from SOAJS_GATEWAY_POLICY_SECRET, else the file named by
// SOAJS_GATEWAY_POLICY_SECRET_FILE, never from the registry. Without one the check is off and
// says so once at error.
//
// The body of a marked call is read before the check, up to maxBodyBytes (413, code 186 above),
// and the service gets that buffer. argsDigest is the SHA-256, hex, of
//   METHOD "\n" path "\n" query "\n" body
// path the API path in the service as received, query the query string sorted by name (the order
// of repeated names kept, application/x-www-form-urlencoded), body the bytes received. It is
// computed before redaction; the arguments sent (params, query, a JSON body) are redacted.

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"math"
	"net/http"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	chimw "github.com/go-chi/chi/v5/middleware"
	"github.com/google/uuid"
	"github.com/soajs/soajs.controller.go/internal/registry"
	"github.com/soajs/soajs.controller.go/pkg/types"
	"go.uber.org/zap"
)

const (
	policyDefaultTimeoutMs = 800
	policyDefaultMaxBody   = 1048576
	policyMaxApprovalID    = 256
	policyRedacted         = "[redacted]"
	policyMaxAnswer        = 1024 * 1024

	// the headers of the gateway's own loopback call of an MCP tool
	policyToolHeader  = "x-soajs-mcp-tool"
	policyTokenHeader = "x-soajs-mcp-call"
)

// policyToken is made when the process starts; only the gateway's own MCP call has it. It is
// never logged.
var policyToken = func() string {
	b := make([]byte, 32)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}()

// policyLoopbackHeaders are the headers callTool adds to the loopback call of a tool.
func policyLoopbackHeaders(toolName string) map[string]string {
	return map[string]string{policyToolHeader: toolName, policyTokenHeader: policyToken}
}

// takePolicyTool removes both loopback headers and returns the tool name when the token is ours.
func takePolicyTool(r *http.Request) string {
	name := strings.Join(r.Header.Values(policyToolHeader), ", ")
	given := strings.Join(r.Header.Values(policyTokenHeader), ", ")
	r.Header.Del(policyToolHeader)
	r.Header.Del(policyTokenHeader)
	if name == "" || given == "" || subtle.ConstantTimeCompare([]byte(given), []byte(policyToken)) != 1 {
		return ""
	}
	return name
}

// policyConfigOf is the custom registry gateway policyCheck when enabled is true and url is set.
func policyConfigOf(regData *types.RegistryData) map[string]interface{} {
	if regData == nil {
		return nil
	}
	gateway, _ := regData.CustomRegistry["gateway"].(map[string]interface{})
	value, _ := gateway["value"].(map[string]interface{})
	config, _ := value["policyCheck"].(map[string]interface{})
	if config == nil || config["enabled"] != true {
		return nil
	}
	if url, _ := config["url"].(string); url == "" {
		return nil
	}
	return config
}

// policyServiceEntry is the entry of a service when the configuration marks it.
func policyServiceEntry(config map[string]interface{}, service string) (map[string]interface{}, bool) {
	services, _ := config["services"].(map[string]interface{})
	v, has := services[service]
	if !has {
		return nil, false
	}
	switch e := v.(type) {
	case map[string]interface{}:
		return e, true
	case []interface{}:
		// an object in JavaScript, without apis
		return map[string]interface{}{}, true
	}
	return nil, false
}

// policySegments are the segments of a path, empty ones left out; a segment is not decoded.
func policySegments(path string) []string {
	var out []string
	for _, s := range strings.Split(path, "/") {
		if s != "" {
			out = append(out, s)
		}
	}
	return out
}

// jsDecodeComponent is decodeURIComponent: an escape that does not decode, or bytes that are not
// UTF-8, is an error.
func jsDecodeComponent(s string) (string, error) {
	d, err := decodeURIComponent(s)
	if err != nil {
		return "", err
	}
	if !utf8.ValidString(d) {
		return "", errors.New("URI malformed")
	}
	return d, nil
}

func policyDecoded(segment string) string {
	if d, err := jsDecodeComponent(segment); err == nil {
		return d
	}
	return segment
}

func policyNormalizePath(path string) string {
	return "/" + strings.Join(policySegments(path), "/")
}

func policySegmentsMatch(routeParts, pathParts []string) bool {
	for n, part := range routeParts {
		if strings.HasPrefix(part, ":") && len(part) > 1 {
			continue
		}
		if strings.ToLower(policyDecoded(part)) != strings.ToLower(policyDecoded(pathParts[n])) {
			return false
		}
	}
	return true
}

// policyMatchAPI is the entry of apis ("METHOD /route") that matches a call, "" when none does.
func policyMatchAPI(method, path string, apis []interface{}) string {
	pathParts := policySegments(path)
	for _, a := range apis {
		api, ok := a.(string)
		if !ok {
			continue
		}
		at := strings.Index(api, " ")
		if at == -1 {
			continue
		}
		if strings.ToUpper(strings.TrimSpace(api[:at])) != strings.ToUpper(method) {
			continue
		}
		routeParts := policySegments(strings.TrimSpace(api[at+1:]))
		if len(routeParts) != len(pathParts) {
			continue
		}
		if policySegmentsMatch(routeParts, pathParts) {
			return api
		}
	}
	return ""
}

// policyRouteOfEntry is the route of an entry of apis, normalized.
func policyRouteOfEntry(api string) string {
	return policyNormalizePath(strings.TrimSpace(api[strings.Index(api, " ")+1:]))
}

// policyMarks: the policy check marks the API of a tool (its route as declared).
func policyMarks(regData *types.RegistryData, service, method, route string) bool {
	config := policyConfigOf(regData)
	if config == nil {
		return false
	}
	entry, ok := policyServiceEntry(config, service)
	if !ok {
		return false
	}
	apis, isList := entry["apis"].([]interface{})
	if !isList {
		return true
	}
	return policyMatchAPI(method, route, apis) != ""
}

var (
	policySecretMu    sync.Mutex
	policySecretFiles = map[string]string{}
)

// policySecret is the shared secret: the environment, else a mounted file read once.
func policySecret() string {
	if v := os.Getenv("SOAJS_GATEWAY_POLICY_SECRET"); v != "" {
		return v
	}
	file := os.Getenv("SOAJS_GATEWAY_POLICY_SECRET_FILE")
	if file == "" {
		return ""
	}
	policySecretMu.Lock()
	defer policySecretMu.Unlock()
	if v, ok := policySecretFiles[file]; ok {
		return v
	}
	read := ""
	if b, err := os.ReadFile(file); err == nil {
		read = strings.TrimSpace(string(b))
	}
	policySecretFiles[file] = read
	return read
}

// policySortedQuery is URLSearchParams sort and toString: the pairs sorted by name in UTF-16
// order, a repeated name keeping its order, serialized as application/x-www-form-urlencoded.
func policySortedQuery(raw string) string {
	type pair struct{ k, v string }
	var pairs []pair
	for _, p := range strings.Split(raw, "&") {
		if p == "" {
			continue
		}
		k, v, _ := strings.Cut(p, "=")
		pairs = append(pairs, pair{utf8Body([]byte(unescapeQuery(k))), utf8Body([]byte(unescapeQuery(v)))})
	}
	sort.SliceStable(pairs, func(i, j int) bool { return jsLess(pairs[i].k, pairs[j].k) })
	parts := make([]string, len(pairs))
	for i, p := range pairs {
		parts[i] = formEncode(p.k) + "=" + formEncode(p.v)
	}
	return strings.Join(parts, "&")
}

func policyArgsDigest(method, path, query string, body []byte) string {
	h := sha256.New()
	h.Write([]byte(method + "\n" + path + "\n" + query + "\n"))
	h.Write(body)
	return "sha256:" + hex.EncodeToString(h.Sum(nil))
}

// policyParamsOf are the path parameters of a call by the route as declared, decoded.
func policyParamsOf(route, path string) *omap {
	params := newOmap()
	routeParts, pathParts := policySegments(route), policySegments(path)
	if len(routeParts) != len(pathParts) {
		return params
	}
	for i, part := range routeParts {
		if strings.HasPrefix(part, ":") && len(part) > 1 {
			params.set(part[1:], policyDecoded(pathParts[i]))
		}
	}
	return params
}

// policyUndefined stands for a JavaScript undefined: the body of a call that has none.
type policyUndefined struct{}

// policyRedactPath replaces the value at a dotted path ("body.card", "body.items.*.card").
func policyRedactPath(v interface{}, parts []string) {
	if len(parts) == 0 {
		return
	}
	head, rest := parts[0], parts[1:]
	switch o := v.(type) {
	case *omap:
		keys := []string{head}
		if head == "*" {
			keys = o.jsKeys()
		}
		for _, k := range keys {
			if !o.has(k) {
				continue
			}
			if len(rest) == 0 {
				o.set(k, policyRedacted)
			} else {
				policyRedactPath(o.m[k], rest)
			}
		}
	case []interface{}:
		var idx []int
		if head == "*" {
			for i := range o {
				idx = append(idx, i)
			}
		} else if isArrayIndex(head) {
			if i, err := strconv.Atoi(head); err == nil && i < len(o) {
				idx = append(idx, i)
			}
		}
		for _, i := range idx {
			if len(rest) == 0 {
				o[i] = policyRedacted
			} else {
				policyRedactPath(o[i], rest)
			}
		}
	}
}

// policyRedactFields are the fields to redact for a call: the keys ("METHOD /route") normalized
// as the apis are.
func policyRedactFields(redact map[string]interface{}, method, route string) []string {
	var fields []string
	keys := make([]string, 0, len(redact))
	for k := range redact {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, key := range keys {
		at := strings.Index(key, " ")
		if at == -1 || strings.ToUpper(strings.TrimSpace(key[:at])) != method {
			continue
		}
		list, ok := redact[key].([]interface{})
		if !ok || strings.ToLower(policyNormalizePath(strings.TrimSpace(key[at+1:]))) != strings.ToLower(route) {
			continue
		}
		for _, f := range list {
			if s, ok := f.(string); ok {
				fields = append(fields, s)
			}
		}
	}
	return fields
}

// errPolicyBodyTooLarge: the body is larger than maxBodyBytes.
var errPolicyBodyTooLarge = errors.New("body too large")

// policyReadBody reads the body of a call, at most max bytes.
func policyReadBody(r *http.Request, max int64) ([]byte, error) {
	if r.ContentLength > max {
		return nil, errPolicyBodyTooLarge
	}
	if r.Body == nil || r.Body == http.NoBody {
		return []byte{}, nil
	}
	b, err := io.ReadAll(io.LimitReader(r.Body, max+1))
	if err != nil {
		return nil, err
	}
	if int64(len(b)) > max {
		return nil, errPolicyBodyTooLarge
	}
	return b, nil
}

// policySubject is the AuthZEN subject: the signed-in user, an agent when its token is
// restricted, else the tenant.
func policySubject(soajsCtx *SOAJSContext) *omap {
	tenant := soajsCtx.Tenant
	var id, code, main interface{}
	if tenant.ID != "" {
		id = tenant.ID
	}
	if tenant.Code != "" {
		code = tenant.Code
	}
	if tenant.Main != nil && tenant.Main.ID != "" {
		var mainCode interface{}
		if tenant.Main.Code != "" {
			mainCode = tenant.Main.Code
		}
		main = newOmap().set("id", tenant.Main.ID).set("code", mainCode)
	}
	if user := eventUser(soajsCtx, soajsCtx.Controller.ServiceParams); user != nil && (user.ID != "" || user.Username != "") {
		kind := "user"
		if user.Agent {
			kind = "agent"
		}
		uid := user.ID
		if uid == "" {
			uid = user.Username
		}
		var username interface{}
		if user.Username != "" {
			username = user.Username
		}
		return newOmap().set("type", kind).set("id", uid).
			set("properties", newOmap().set("username", username).
				set("tenant", newOmap().set("id", id).set("code", code).set("main", main)))
	}
	return newOmap().set("type", "tenant").set("id", id).set("properties", newOmap().set("code", code).set("main", main))
}

// policyApprovalID is the approval id a client repeats a call with: printable, at most 256.
func policyApprovalID(r *http.Request) string {
	v := strings.Join(r.Header.Values("approval-id"), ", ")
	if v == "" || len(v) > policyMaxApprovalID {
		return ""
	}
	for i := 0; i < len(v); i++ {
		if v[i] < 0x21 || v[i] > 0x7e {
			return ""
		}
	}
	return v
}

// policyAnswer is what the check answered: decision allow, deny or pending, or err.
type policyAnswer struct {
	decision                string
	approvalID              string
	retryAfter              *int
	reasonUser, reasonAdmin string
	err                     string
}

var policyClient = &http.Client{
	CheckRedirect: func(*http.Request, []*http.Request) error { return errors.New("redirect") },
}

func policyNumber(v interface{}) (float64, bool) {
	switch n := v.(type) {
	case float64:
		return n, true
	case json.Number:
		f, err := n.Float64()
		return f, err == nil
	}
	return 0, false
}

// policyAsk sends the question and reads the answer.
func policyAsk(config map[string]interface{}, secret string, question *omap) policyAnswer {
	timeoutMs := float64(policyDefaultTimeoutMs)
	if t, ok := policyNumber(config["timeoutMs"]); ok && t > 0 {
		timeoutMs = t
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Duration(timeoutMs*float64(time.Millisecond)))
	defer cancel()
	url, _ := config["url"].(string)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, strings.NewReader(jsStringify(question)))
	if err != nil {
		return policyAnswer{err: "request failed: " + err.Error()}
	}
	header, _ := config["secretHeader"].(string)
	if header == "" {
		header = "x-check-secret"
	}
	req.Header.Set("content-type", "application/json")
	req.Header.Set("accept", "application/json")
	req.Header.Set(strings.ToLower(header), secret)
	resp, err := policyClient.Do(req)
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) || ctx.Err() != nil {
			return policyAnswer{err: "timed out after " + jsFormatNumber(timeoutMs) + " ms"}
		}
		return policyAnswer{err: "request failed: " + err.Error()}
	}
	defer resp.Body.Close()
	text, err := io.ReadAll(io.LimitReader(resp.Body, policyMaxAnswer))
	if err != nil {
		if ctx.Err() != nil {
			return policyAnswer{err: "timed out after " + jsFormatNumber(timeoutMs) + " ms"}
		}
		return policyAnswer{err: "request failed: " + err.Error()}
	}
	if resp.StatusCode != http.StatusOK {
		return policyAnswer{err: "status " + strconv.Itoa(resp.StatusCode)}
	}
	parsed, err := parseJSON(text)
	if err != nil {
		return policyAnswer{err: "the answer is not JSON"}
	}
	answer := asOmap(parsed)
	if answer == nil {
		return policyAnswer{err: "the answer has no boolean decision"}
	}
	decision, isBool := answer.m["decision"].(bool)
	if !isBool {
		return policyAnswer{err: "the answer has no boolean decision"}
	}
	if decision {
		return policyAnswer{decision: "allow"}
	}
	ctxAnswer := asOmap(answer.m["context"])
	pending, _ := ctxAnswer.get("pending")
	switch p := pending.(type) {
	case *omap:
		id, _ := p.m["approvalId"].(string)
		if id == "" {
			return policyAnswer{err: "a pending answer without approvalId"}
		}
		out := policyAnswer{decision: "pending", approvalID: id}
		if n, ok := policyNumber(p.m["retryAfter"]); ok && n >= 0 {
			v := int(math.Ceil(n))
			out.retryAfter = &v
		}
		return out
	case []interface{}:
		// an object in JavaScript, without approvalId
		return policyAnswer{err: "a pending answer without approvalId"}
	}
	out := policyAnswer{decision: "deny"}
	out.reasonUser, _ = ctxAnswer.get2("reason_user")
	out.reasonAdmin, _ = ctxAnswer.get2("reason_admin")
	return out
}

// get2 is the string at k, "" for any other value.
func (o *omap) get2(k string) (string, bool) {
	v, ok := o.get(k)
	s, isString := v.(string)
	return s, ok && isString
}

// PolicyCheck is the policy check middleware, after mt and before idempotency.
func PolicyCheck(reg registry.Registry, env string, logger *zap.Logger) Middleware {
	env = strings.ToLower(env)
	var once sync.Map
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			// the tool name of an MCP tool call, only from the gateway's own loopback call; both
			// headers are removed whatever the configuration
			mcpTool := takePolicyTool(r)

			soajsCtx := GetSOAJSContext(r.Context())
			regData := reg.Get()
			config := policyConfigOf(regData)
			if config == nil || soajsCtx == nil || soajsCtx.Tenant == nil || soajsCtx.Controller == nil ||
				soajsCtx.Controller.ServiceParams == nil || soajsCtx.Controller.ServiceParams.URLInfo == nil {
				next.ServeHTTP(w, r)
				return
			}
			params := soajsCtx.Controller.ServiceParams
			if params.GatewayAPI || params.Proxy {
				next.ServeHTTP(w, r)
				return
			}
			info := params.URLInfo
			service := info.ServiceName
			entry, ok := policyServiceEntry(config, service)
			if !ok {
				next.ServeHTTP(w, r)
				return
			}
			method := strings.ToUpper(r.Method)
			path := "/"
			if segments := strings.Split(info.OriginalPath, "/"); len(segments) > 2 {
				path = "/" + strings.Join(segments[2:], "/")
			}
			matched := ""
			if apis, isList := entry["apis"].([]interface{}); isList {
				if matched = policyMatchAPI(method, path, apis); matched == "" {
					next.ServeHTTP(w, r)
					return
				}
			}
			secret := policySecret()
			if secret == "" {
				if _, logged := once.LoadOrStore("secret", true); !logged {
					logger.Error("Policy check: no secret in SOAJS_GATEWAY_POLICY_SECRET or SOAJS_GATEWAY_POLICY_SECRET_FILE. The policy check is off.")
				}
				next.ServeHTTP(w, r)
				return
			}

			// matched, named and redacted on the normalized path; the path as received goes in
			// resource.properties.path and argsDigest
			normalized := policyNormalizePath(path)
			route := normalized
			if matched != "" {
				route = policyRouteOfEntry(matched)
			} else if api := params.ACL.API(normalized); api != nil && api.Route != "" {
				route = api.Route
			}
			action := method + " " + route
			approvalID := policyApprovalID(r)
			if approvalID != "" {
				soajsCtx.Marks.ApprovalID = approvalID
			}
			maxBody := int64(policyDefaultMaxBody)
			if n, ok := policyNumber(config["maxBodyBytes"]); ok && n > 0 {
				maxBody = int64(n)
			}
			onError := "deny"
			switch {
			case truthy(entry["onError"]):
				onError, _ = entry["onError"].(string)
			case truthy(config["onError"]):
				onError, _ = config["onError"].(string)
			}
			if onError != "allow" {
				onError = "deny"
			}

			body, err := policyReadBody(r, maxBody)
			if err != nil {
				soajsCtx.Marks.Policy = "error"
				if errors.Is(err, errPolicyBodyTooLarge) {
					w.Header().Set("Connection", "close")
					_ = WriteError(w, http.StatusRequestEntityTooLarge, 186, "Request body too large for the policy check.")
					return
				}
				logger.Error("Policy check of [" + service + " " + action + "]: " + err.Error())
				_ = WriteError(w, http.StatusBadRequest, 186, "The request body could not be read.")
				return
			}
			// the service gets the body read here
			if len(body) == 0 {
				r.Body = http.NoBody
			} else {
				r.Body = io.NopCloser(bytes.NewReader(body))
			}

			digest := policyArgsDigest(method, path, policySortedQuery(r.URL.RawQuery), body)
			query := newOmap()
			q := parseQueryString(r.URL.RawQuery)
			for _, k := range q.keys {
				query.set(utf8Body([]byte(k)), utf8Body([]byte(q.values[k])))
			}
			args := newOmap().set("params", policyParamsOf(route, normalized)).set("query", query).set("body", policyUndefined{})
			if len(body) > 0 {
				if v, err := parseJSON(body); err == nil {
					args.set("body", v)
				}
			}
			if redact, ok := entry["redact"].(map[string]interface{}); ok {
				for _, f := range policyRedactFields(redact, method, route) {
					if f != "" {
						policyRedactPath(args, strings.Split(f, "."))
					}
				}
			}

			var version interface{}
			if info.ServiceVersion != "" {
				version = info.ServiceVersion
			}
			props := newOmap().set("service", service).set("version", version).set("path", path).
				set("params", args.m["params"]).set("query", args.m["query"])
			if _, undefined := args.m["body"].(policyUndefined); !undefined {
				props.set("body", args.m["body"])
			}
			var product, pkg interface{}
			if key := soajsCtx.Key; key != nil {
				if key.Application.Product != "" {
					product = key.Application.Product
				}
				if key.Application.Package != "" {
					pkg = key.Application.Package
				}
			}
			requestID := chimw.GetReqID(r.Context())
			if requestID == "" {
				requestID = uuid.New().String()
			}
			var tool, approval interface{}
			if mcpTool != "" {
				tool = mcpTool
			}
			if approvalID != "" {
				approval = approvalID
			}
			question := newOmap().
				set("subject", policySubject(soajsCtx)).
				set("action", newOmap().set("name", action).set("properties", newOmap().set("method", method))).
				set("resource", newOmap().set("type", "api").set("id", service+"/"+info.ServiceVersion+route).set("properties", props)).
				set("context", newOmap().set("requestId", requestID).set("env", env).set("product", product).set("package", pkg).
					set("argsDigest", digest).set("mcpTool", tool).set("approvalId", approval))

			answer := policyAsk(config, secret, question)
			if answer.err != "" {
				logger.Error("Policy check of [" + service + " " + action + "]: " + answer.err + ", onError " + onError + ".")
				soajsCtx.Marks.Policy = "error"
				if onError == "allow" {
					next.ServeHTTP(w, r)
					return
				}
				_ = WriteError(w, http.StatusServiceUnavailable, 185, "The policy check is unavailable.")
				return
			}
			soajsCtx.Marks.Policy = answer.decision
			switch answer.decision {
			case "allow":
				next.ServeHTTP(w, r)
			case "pending":
				soajsCtx.Marks.ApprovalID = answer.approvalID
				if answer.retryAfter != nil {
					w.Header().Set("Retry-After", strconv.Itoa(*answer.retryAfter))
				}
				noteCode(w, 183)
				var retryAfter interface{}
				if answer.retryAfter != nil {
					retryAfter = *answer.retryAfter
				}
				_ = WriteJSON(w, http.StatusPreconditionRequired, struct {
					Result     bool        `json:"result"`
					Errors     *SOAJSError `json:"errors"`
					ApprovalID string      `json:"approvalId"`
					RetryAfter interface{} `json:"retryAfter"`
				}{false, NewSOAJSError(183, "Waiting for approval."), answer.approvalID, retryAfter})
			default:
				if answer.reasonAdmin != "" {
					logger.Error("Policy check of [" + service + " " + action + "] refused: " + answer.reasonAdmin)
				}
				msg := answer.reasonUser
				if msg == "" {
					msg = "Refused by the policy check."
				}
				_ = WriteError(w, http.StatusForbidden, 184, msg)
			}
		})
	}
}
