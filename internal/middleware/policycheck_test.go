package middleware

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/soajs/soajs.controller.go/pkg/types"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
)

const policySecretValue = "test-policy-secret"

// policyCheckServer is a local check service: it records each question and answers with answer.
type policyCheckServer struct {
	mu     sync.Mutex
	asked  []policyAsked
	answer func(w http.ResponseWriter)
	url    string
}

type policyAsked struct {
	header http.Header
	path   string
	body   string
}

func newPolicyCheckServer(t *testing.T) *policyCheckServer {
	s := &policyCheckServer{}
	s.answerWith(200, `{"decision":true}`, 0)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		s.mu.Lock()
		s.asked = append(s.asked, policyAsked{r.Header.Clone(), r.URL.Path, string(b)})
		answer := s.answer
		s.mu.Unlock()
		answer(w)
	}))
	t.Cleanup(srv.Close)
	s.url = srv.URL + "/access/v1/evaluation"
	return s
}

func (s *policyCheckServer) answerWith(status int, body string, delay time.Duration) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.answer = func(w http.ResponseWriter) {
		if delay > 0 {
			time.Sleep(delay)
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}
}

func (s *policyCheckServer) questions() []policyAsked {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]policyAsked(nil), s.asked...)
}

// policyEnv is a gateway chain: URL, GotoService, the tenant and user as mt sets them, the policy
// check, idempotency, then the service.
type policyEnv struct {
	e        *proxyEnv
	check    *policyCheckServer
	idem     *MemoryIdempotency
	marks    EventMarks
	served   int
	logs     *observer.ObservedLogs
	logger   *zap.Logger
	user     map[string]interface{}
	main     *types.TenantRef
	reqID    string
	mu       sync.Mutex
	policyMw Middleware
}

func newPolicyEnv(t *testing.T) *policyEnv {
	t.Setenv("SOAJS_GATEWAY_POLICY_SECRET", policySecretValue)
	t.Setenv("SOAJS_GATEWAY_POLICY_SECRET_FILE", "")
	pe := &policyEnv{check: newPolicyCheckServer(t)}
	pe.e = newProxyEnv(t, func(w http.ResponseWriter, r *http.Request) {
		pe.mu.Lock()
		pe.served++
		pe.mu.Unlock()
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"result":true,"data":{}}`))
	})
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	pe.idem = NewMemoryIdempotency(ctx)
	core, logs := observer.New(zap.ErrorLevel)
	pe.logs, pe.logger = logs, zap.New(core)
	pe.setConfig(map[string]interface{}{
		"enabled":      true,
		"url":          pe.check.url,
		"secretHeader": "x-check-secret",
		"timeoutMs":    300.0,
		"services": map[string]interface{}{"svc": map[string]interface{}{
			"apis": []interface{}{"POST /orders", "DELETE /orders/:id", "GET /orders/:id/label"},
		}},
	}, nil)
	pe.policyMw = PolicyCheck(pe.e.reg, "DEV", pe.logger)
	return pe
}

func (pe *policyEnv) setConfig(policy map[string]interface{}, idempotency map[string]interface{}) {
	value := map[string]interface{}{"policyCheck": policy}
	if idempotency != nil {
		value["idempotency"] = idempotency
	}
	pe.e.reg.data.CustomRegistry = map[string]interface{}{"gateway": map[string]interface{}{"value": value}}
}

func (pe *policyEnv) policy() map[string]interface{} {
	gateway := pe.e.reg.data.CustomRegistry["gateway"].(map[string]interface{})
	return gateway["value"].(map[string]interface{})["policyCheck"].(map[string]interface{})
}

func (pe *policyEnv) serve(req *http.Request) *httptest.ResponseRecorder {
	e := pe.e
	handler := Context(zap.NewNop(), "test")(URL(nil)(GotoService(e.reg, e.aw, e.monitor(), &mockProvision{}, GatewayService{Name: "controller", Version: "1"})(
		http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			c := GetSOAJSContext(r.Context())
			c.Tenant = &types.Tenant{ID: "t1", Code: "TNT", Main: pe.main}
			c.Key = &types.Key{Application: types.KeyApplication{Product: "PROD", Package: "PROD_PCK"}}
			if pe.user != nil {
				c.Controller.ServiceParams.OAuthToken = &types.AccessToken{User: pe.user}
			}
			pe.policyMw(Idempotency(e.reg, map[string]IdempotencyModel{"memory": pe.idem}, zap.NewNop())(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				c.Controller.Gotoservice(w, r)
			}))).ServeHTTP(w, r)
			pe.marks = c.Marks
		}))))
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	return rec
}

func policyRequest(method, target, body string, headers map[string]string) *http.Request {
	var reader io.Reader = http.NoBody
	if body != "" {
		reader = strings.NewReader(body)
	}
	req := httptest.NewRequest(method, target, reader)
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	return req
}

func policyDigest(method, path, query, body string) string {
	h := sha256.Sum256([]byte(method + "\n" + path + "\n" + query + "\n" + body))
	return "sha256:" + hex.EncodeToString(h[:])
}

func question(t *testing.T, a policyAsked) map[string]interface{} {
	t.Helper()
	var q map[string]interface{}
	if err := json.Unmarshal([]byte(a.body), &q); err != nil {
		t.Fatalf("question %s: %v", a.body, err)
	}
	return q
}

func dig(v interface{}, path ...string) interface{} {
	for _, p := range path {
		m, _ := v.(map[string]interface{})
		v = m[p]
	}
	return v
}

func TestPolicyCheck_OffOrNotMarked(t *testing.T) {
	pe := newPolicyEnv(t)
	pe.e.reg.data.CustomRegistry = map[string]interface{}{}
	if rec := pe.serve(policyRequest("POST", "/svc/orders", `{"a":1}`, nil)); rec.Code != 200 {
		t.Fatalf("off: %d", rec.Code)
	}
	pe.setConfig(map[string]interface{}{"enabled": "true", "url": pe.check.url}, nil)
	pe.serve(policyRequest("POST", "/svc/orders", `{"a":1}`, nil))
	pe.setConfig(map[string]interface{}{"enabled": true, "url": ""}, nil)
	pe.serve(policyRequest("POST", "/svc/orders", `{"a":1}`, nil))
	pe.setConfig(map[string]interface{}{"enabled": true, "url": pe.check.url, "services": map[string]interface{}{"svc": map[string]interface{}{"apis": []interface{}{"POST /orders"}}}}, nil)
	pe.serve(policyRequest("PUT", "/svc/orders/42", `{"a":1}`, nil))
	pe.serve(policyRequest("POST", "/svc/other", `{"a":1}`, nil))
	if n := len(pe.check.questions()); n != 0 {
		t.Fatalf("asked %d", n)
	}
	if pe.served != 5 || pe.e.body.Load() != `{"a":1}` || pe.marks.Policy != "" {
		t.Errorf("served %d body %v marks %+v", pe.served, pe.e.body.Load(), pe.marks)
	}
	// no secret: off, said once
	os.Setenv("SOAJS_GATEWAY_POLICY_SECRET", "")
	pe.serve(policyRequest("POST", "/svc/orders", `{}`, nil))
	pe.serve(policyRequest("POST", "/svc/orders", `{}`, nil))
	if n := len(pe.check.questions()); n != 0 || pe.logs.FilterMessageSnippet("no secret").Len() != 1 {
		t.Errorf("no secret: asked %d, logs %v", n, pe.logs.All())
	}
}

func TestPolicyCheck_AllowQuestion(t *testing.T) {
	pe := newPolicyEnv(t)
	pe.user = map[string]interface{}{"id": "u1", "username": "agent1", "restrictedTo": map[string]interface{}{"key": "k"}}
	body := `{"amount": 1200, "to": "x"}`
	rec := pe.serve(policyRequest("POST", "/svc/orders?z=2&a=1&a=0", body, nil))
	if rec.Code != 200 {
		t.Fatalf("%d %s", rec.Code, rec.Body.String())
	}
	asked := pe.check.questions()
	if len(asked) != 1 || asked[0].path != "/access/v1/evaluation" || asked[0].header.Get("x-check-secret") != policySecretValue {
		t.Fatalf("asked %+v", asked)
	}
	want := `{"subject":{"type":"agent","id":"u1","properties":{"username":"agent1","tenant":{"id":"t1","code":"TNT","main":null}}},` +
		`"action":{"name":"POST /orders","properties":{"method":"POST"}},` +
		`"resource":{"type":"api","id":"svc/2/orders","properties":{"service":"svc","version":"2","path":"/orders","params":{},"query":{"z":"2","a":"0"},"body":{"amount":1200,"to":"x"}}},` +
		`"context":{"requestId":"REQ","env":"dev","product":"PROD","package":"PROD_PCK","argsDigest":"` + policyDigest("POST", "/orders", "a=1&a=0&z=2", body) + `","mcpTool":null,"approvalId":null}}`
	got := asked[0].body
	q := question(t, asked[0])
	got = strings.Replace(got, `"requestId":"`+q["context"].(map[string]interface{})["requestId"].(string)+`"`, `"requestId":"REQ"`, 1)
	if got != want {
		t.Errorf("question\n got %s\nwant %s", got, want)
	}
	if pe.e.body.Load() != body || pe.marks.Policy != "allow" {
		t.Errorf("service body %v marks %+v", pe.e.body.Load(), pe.marks)
	}
}

func TestPolicyCheck_SubjectsParamsAndUnknownFields(t *testing.T) {
	pe := newPolicyEnv(t)
	pe.check.answerWith(200, `{"decision":true,"context":{"reason_admin":"fine","x":1},"extra":[1]}`, 0)
	pe.user = map[string]interface{}{"id": "u2", "username": "bob"}
	pe.main = &types.TenantRef{ID: "t0", Code: "MAIN"}
	if rec := pe.serve(policyRequest("DELETE", "/svc/orders/a%20b", "", nil)); rec.Code != 200 {
		t.Fatalf("%d", rec.Code)
	}
	q := question(t, pe.check.questions()[0])
	if s, _ := json.Marshal(q["subject"]); string(s) != `{"id":"u2","properties":{"tenant":{"code":"TNT","id":"t1","main":{"code":"MAIN","id":"t0"}},"username":"bob"},"type":"user"}` {
		t.Errorf("subject %s", s)
	}
	if dig(q, "action", "name") != "DELETE /orders/:id" || dig(q, "resource", "id") != "svc/2/orders/:id" || dig(q, "resource", "properties", "params", "id") != "a b" {
		t.Errorf("question %v", q)
	}
	if _, has := dig(q, "resource", "properties").(map[string]interface{})["body"]; has {
		t.Error("no body")
	}
	if dig(q, "context", "argsDigest") != policyDigest("DELETE", "/orders/a%20b", "", "") {
		t.Errorf("digest %v", dig(q, "context", "argsDigest"))
	}
	pe.user, pe.main = nil, nil
	pe.serve(policyRequest("GET", "/svc/orders/1/label", "", nil))
	if s, _ := json.Marshal(question(t, pe.check.questions()[1])["subject"]); string(s) != `{"id":"t1","properties":{"code":"TNT","main":null},"type":"tenant"}` {
		t.Errorf("tenant subject %s", s)
	}
}

func TestPolicyCheck_NoApisNotJSONAndRedaction(t *testing.T) {
	pe := newPolicyEnv(t)
	pe.policy()["services"] = map[string]interface{}{"svc": map[string]interface{}{}}
	pe.serve(policyRequest("GET", "/svc/anything/here", "", nil))
	if q := question(t, pe.check.questions()[0]); dig(q, "action", "name") != "GET /anything/here" {
		t.Errorf("every API: %v", dig(q, "action", "name"))
	}
	pe.serve(policyRequest("POST", "/svc/orders", "a=1&b=2", map[string]string{"Content-Type": "application/x-www-form-urlencoded"}))
	q := question(t, pe.check.questions()[1])
	if _, has := dig(q, "resource", "properties").(map[string]interface{})["body"]; has || dig(q, "context", "argsDigest") != policyDigest("POST", "/orders", "", "a=1&b=2") {
		t.Errorf("not JSON %v", q)
	}
	if pe.e.body.Load() != "a=1&b=2" {
		t.Errorf("service body %v", pe.e.body.Load())
	}

	pe.policy()["services"] = map[string]interface{}{"svc": map[string]interface{}{
		"apis":   []interface{}{"POST /orders"},
		"redact": map[string]interface{}{"post /Orders/": []interface{}{"body.card", "body.items.*.secret", "query.token", "body.missing.field"}},
	}}
	body := `{"card":"4111","items":[{"secret":"s1","n":1},{"n":2}],"amount":5}`
	pe.serve(policyRequest("POST", "/svc/orders/?token=abc&x=1", body, nil))
	asked := pe.check.questions()
	raw := asked[len(asked)-1].body
	if !strings.Contains(raw, `"query":{"token":"[redacted]","x":"1"},"body":{"card":"[redacted]","items":[{"secret":"[redacted]","n":1},{"n":2}],"amount":5}`) {
		t.Errorf("redacted %s", raw)
	}
	if q := question(t, asked[len(asked)-1]); dig(q, "context", "argsDigest") != policyDigest("POST", "/orders/", "token=abc&x=1", body) {
		t.Errorf("digest on the original %v", dig(q, "context", "argsDigest"))
	}
	if pe.e.body.Load() != body {
		t.Errorf("the service gets the original")
	}
}

func TestPolicyCheck_DenyAndPending(t *testing.T) {
	pe := newPolicyEnv(t)
	pe.check.answerWith(200, `{"decision":false,"context":{"reason_user":"Over your limit.","reason_admin":"rule 7"}}`, 0)
	rec := pe.serve(policyRequest("POST", "/svc/orders", `{"a":1}`, nil))
	if rec.Code != 403 || rec.Body.String() != `{"result":false,"errors":{"codes":[184],"details":[{"code":184,"message":"Over your limit."}]}}` {
		t.Fatalf("deny %d %s", rec.Code, rec.Body.String())
	}
	if pe.served != 0 || pe.marks.Policy != "deny" || pe.logs.FilterMessageSnippet("rule 7").Len() != 1 {
		t.Errorf("served %d marks %+v", pe.served, pe.marks)
	}
	pe.check.answerWith(200, `{"decision":false}`, 0)
	if rec := pe.serve(policyRequest("POST", "/svc/orders", `{}`, nil)); !strings.Contains(rec.Body.String(), `"message":"Refused by the policy check."`) {
		t.Errorf("default reason %s", rec.Body.String())
	}

	pe.check.answerWith(200, `{"decision":false,"context":{"pending":{"approvalId":"ap-1","retryAfter":29.2}}}`, 0)
	rec = pe.serve(policyRequest("DELETE", "/svc/orders/42", "", nil))
	if rec.Code != 428 || rec.Header().Get("Retry-After") != "30" ||
		rec.Body.String() != `{"result":false,"errors":{"codes":[183],"details":[{"code":183,"message":"Waiting for approval."}]},"approvalId":"ap-1","retryAfter":30}` {
		t.Fatalf("pending %d %v %s", rec.Code, rec.Header(), rec.Body.String())
	}
	if pe.marks.Policy != "pending" || pe.marks.ApprovalID != "ap-1" || pe.served != 0 {
		t.Errorf("marks %+v", pe.marks)
	}
	pe.check.answerWith(200, `{"decision":true}`, 0)
	if rec := pe.serve(policyRequest("DELETE", "/svc/orders/42", "", map[string]string{"approval-id": "ap-1"})); rec.Code != 200 {
		t.Fatalf("retry %d", rec.Code)
	}
	asked := pe.check.questions()
	last, first := question(t, asked[len(asked)-1]), question(t, asked[len(asked)-2])
	if dig(last, "context", "approvalId") != "ap-1" || dig(last, "context", "argsDigest") != dig(first, "context", "argsDigest") {
		t.Errorf("retry question %v", last["context"])
	}
	if pe.marks.Policy != "allow" || pe.marks.ApprovalID != "ap-1" {
		t.Errorf("retry marks %+v", pe.marks)
	}

	// no retryAfter: no header, null; an approval id that is too long is not sent
	pe.check.answerWith(200, `{"decision":false,"context":{"pending":{"approvalId":"ap-2"}}}`, 0)
	rec = pe.serve(policyRequest("POST", "/svc/orders", `{}`, map[string]string{"approval-id": strings.Repeat("x", 300)}))
	if rec.Header().Get("Retry-After") != "" || !strings.HasSuffix(rec.Body.String(), `"approvalId":"ap-2","retryAfter":null}`) {
		t.Errorf("no retryAfter %v %s", rec.Header(), rec.Body.String())
	}
	asked = pe.check.questions()
	if dig(question(t, asked[len(asked)-1]), "context", "approvalId") != nil {
		t.Error("too long an approval id")
	}
}

func TestPolicyCheck_Errors(t *testing.T) {
	cases := []struct {
		name   string
		status int
		body   string
		delay  time.Duration
		url    string
	}{
		{"timeout", 200, `{"decision":true}`, time.Second, ""},
		{"status 500", 500, `{"decision":true}`, 0, ""},
		{"not JSON", 200, `<html>`, 0, ""},
		{"no boolean decision", 200, `{"decision":"true"}`, 0, ""},
		{"not an object", 200, `[true]`, 0, ""},
		{"pending without approvalId", 200, `{"decision":false,"context":{"pending":{"retryAfter":3}}}`, 0, ""},
		{"pending as a list", 200, `{"decision":false,"context":{"pending":[]}}`, 0, ""},
		{"refused connection", 200, ``, 0, "http://127.0.0.1:1/check"},
	}
	for _, c := range cases {
		pe := newPolicyEnv(t)
		pe.check.answerWith(c.status, c.body, c.delay)
		if c.url != "" {
			pe.policy()["url"] = c.url
		}
		start := time.Now()
		rec := pe.serve(policyRequest("POST", "/svc/orders", `{"a":1}`, nil))
		if rec.Code != 503 || !strings.Contains(rec.Body.String(), `"codes":[185]`) || pe.marks.Policy != "error" || pe.served != 0 {
			t.Errorf("%s: %d %s %+v", c.name, rec.Code, rec.Body.String(), pe.marks)
		}
		if time.Since(start) > 900*time.Millisecond {
			t.Errorf("%s: took %s", c.name, time.Since(start))
		}
		for _, e := range pe.logs.All() {
			if strings.Contains(e.Message, policySecretValue) {
				t.Errorf("%s: the secret is logged", c.name)
			}
		}
	}
	// onError allow, per service; global; a service deny over a global allow
	pe := newPolicyEnv(t)
	pe.check.answerWith(200, `{"decision":true}`, time.Second)
	pe.policy()["services"].(map[string]interface{})["svc"].(map[string]interface{})["onError"] = "allow"
	if rec := pe.serve(policyRequest("POST", "/svc/orders", `{"a":1}`, nil)); rec.Code != 200 || pe.marks.Policy != "error" || pe.e.body.Load() != `{"a":1}` {
		t.Errorf("service allow %d %+v", rec.Code, pe.marks)
	}
	delete(pe.policy()["services"].(map[string]interface{})["svc"].(map[string]interface{}), "onError")
	pe.policy()["onError"] = "allow"
	pe.policy()["url"] = "http://127.0.0.1:1/check"
	if rec := pe.serve(policyRequest("POST", "/svc/orders", `{}`, nil)); rec.Code != 200 {
		t.Errorf("global allow %d", rec.Code)
	}
	pe.policy()["services"].(map[string]interface{})["svc"].(map[string]interface{})["onError"] = "deny"
	if rec := pe.serve(policyRequest("POST", "/svc/orders", `{}`, nil)); rec.Code != 503 {
		t.Errorf("service deny %d", rec.Code)
	}
}

func TestPolicyCheck_BodyLimit(t *testing.T) {
	pe := newPolicyEnv(t)
	pe.policy()["maxBodyBytes"] = 10.0
	rec := pe.serve(policyRequest("POST", "/svc/orders", `{"a":"0123456789"}`, nil))
	if rec.Code != 413 || !strings.Contains(rec.Body.String(), `"codes":[186]`) || rec.Header().Get("Connection") != "close" || len(pe.check.questions()) != 0 {
		t.Fatalf("content-length %d %s", rec.Code, rec.Body.String())
	}
	// chunked: no Content-Length
	req := policyRequest("POST", "/svc/orders", `{"a":"0123456789"}`, nil)
	req.ContentLength = -1
	req.Body = io.NopCloser(strings.NewReader(`{"a":"0123456789"}`))
	if rec := pe.serve(req); rec.Code != 413 || len(pe.check.questions()) != 0 || pe.served != 0 {
		t.Fatalf("chunked %d", rec.Code)
	}
	pe.policy()["maxBodyBytes"] = 1024.0
	req = policyRequest("POST", "/svc/orders", `{"a":"01"}`, nil)
	req.ContentLength = -1
	req.Body = io.NopCloser(strings.NewReader(`{"a":"01"}`))
	if rec := pe.serve(req); rec.Code != 200 || pe.e.body.Load() != `{"a":"01"}` {
		t.Fatalf("chunked under the limit %d %v", rec.Code, pe.e.body.Load())
	}
}

func TestPolicyCheck_PathVariants(t *testing.T) {
	pe := newPolicyEnv(t)
	pe.check.answerWith(200, `{"decision":false,"context":{"reason_user":"no"}}`, 0)
	cases := []struct{ method, target, action, param, path string }{
		{"DELETE", "/svc/orders/42/", "DELETE /orders/:id", "42", "/orders/42/"},
		{"DELETE", "/svc/ORDERS/42", "DELETE /orders/:id", "42", "/ORDERS/42"},
		{"POST", "/svc/Orders", "POST /orders", "", "/Orders"},
		{"DELETE", "/svc//orders//42", "DELETE /orders/:id", "42", "//orders//42"},
		{"DELETE", "/svc/%6Frders/a%2Fb", "DELETE /orders/:id", "a/b", "/%6Frders/a%2Fb"},
		{"GET", "/svc/orders/x%2Fy/label", "GET /orders/:id/label", "x/y", "/orders/x%2Fy/label"},
	}
	for i, c := range cases {
		body := ""
		if c.method == "POST" {
			body = "{}"
		}
		rec := pe.serve(policyRequest(c.method, c.target, body, nil))
		asked := pe.check.questions()
		if rec.Code != 403 || len(asked) != i+1 {
			t.Errorf("%s %s: %d, asked %d", c.method, c.target, rec.Code, len(asked))
			continue
		}
		q := question(t, asked[i])
		if dig(q, "action", "name") != c.action || dig(q, "resource", "properties", "path") != c.path {
			t.Errorf("%s: %v %v", c.target, dig(q, "action", "name"), dig(q, "resource", "properties", "path"))
		}
		if c.param != "" && dig(q, "resource", "properties", "params", "id") != c.param {
			t.Errorf("%s: params %v", c.target, dig(q, "resource", "properties", "params"))
		}
	}
	if rec := pe.serve(policyRequest("DELETE", "/svc/orders/42/extra", "", nil)); rec.Code != 200 {
		t.Errorf("another API: %d", rec.Code)
	}
	if pe.served != 1 {
		t.Errorf("served %d", pe.served)
	}
}

func TestPolicyCheck_MCPToolHeaders(t *testing.T) {
	pe := newPolicyEnv(t)
	pe.serve(policyRequest("POST", "/svc/orders", "{}", policyLoopbackHeaders("svc_create")))
	forged := map[string]string{policyToolHeader: "svc_create", policyTokenHeader: strings.Repeat("0", 64)}
	pe.serve(policyRequest("POST", "/svc/orders", "{}", forged))
	pe.serve(policyRequest("POST", "/svc/orders", "{}", map[string]string{policyToolHeader: "svc_create"}))
	asked := pe.check.questions()
	if len(asked) != 3 || dig(question(t, asked[0]), "context", "mcpTool") != "svc_create" ||
		dig(question(t, asked[1]), "context", "mcpTool") != nil || dig(question(t, asked[2]), "context", "mcpTool") != nil {
		t.Errorf("mcpTool %v", asked)
	}
	if got := pe.e.got(); got.Header.Get(policyToolHeader) != "" || got.Header.Get(policyTokenHeader) != "" {
		t.Errorf("headers reach the service: %v", got.Header)
	}
	// removed when the check is off too
	pe.e.reg.data.CustomRegistry = map[string]interface{}{}
	pe.serve(policyRequest("POST", "/svc/orders", "{}", policyLoopbackHeaders("svc_create")))
	if got := pe.e.got(); got.Header.Get(policyToolHeader) != "" || got.Header.Get(policyTokenHeader) != "" {
		t.Errorf("off: headers reach the service: %v", got.Header)
	}
}

func TestPolicyCheck_BeforeIdempotency(t *testing.T) {
	pe := newPolicyEnv(t)
	pe.setConfig(pe.policy(), map[string]interface{}{"services": map[string]interface{}{"svc": map[string]interface{}{"enabled": true, "apis": []interface{}{"POST /orders"}}}})
	pe.check.answerWith(200, `{"decision":false,"context":{"pending":{"approvalId":"ap-3","retryAfter":1}}}`, 0)
	key := "3f1c2a9e-8b7d-4c6e-9a5f-1d2e3f4a5b6c"
	if rec := pe.serve(policyRequest("POST", "/svc/orders", `{"a":1}`, map[string]string{"Idempotency-Key": key})); rec.Code != 428 {
		t.Fatalf("%d", rec.Code)
	}
	if pe.idem.Get(idempotencyKey{l1: "t1", l2: key}) != nil {
		t.Fatal("a waiting call took the idempotency lock")
	}
	pe.check.answerWith(200, `{"decision":true}`, 0)
	if rec := pe.serve(policyRequest("POST", "/svc/orders", `{"a":1}`, map[string]string{"Idempotency-Key": key, "approval-id": "ap-3"})); rec.Code != 200 || pe.served != 1 {
		t.Fatalf("retry %d served %d", rec.Code, pe.served)
	}
}

func TestPolicyCheck_ChainOrder(t *testing.T) {
	src, err := os.ReadFile(filepath.Join("..", "server", "controller.go"))
	if err != nil {
		t.Fatal(err)
	}
	s := string(src)
	at := func(sub string) int {
		i := strings.Index(s, sub)
		if i == -1 {
			t.Fatalf("no %s", sub)
		}
		return i
	}
	policy := at("middleware.PolicyCheck(")
	if !(at("middleware.InjectObj(") < policy && policy < at("middleware.Idempotency(") && policy < at("middleware.Traffic(") && policy < at("middleware.Cache(")) {
		t.Error("the policy check is after mt and before idempotency, traffic and cache")
	}
}

func TestPolicyCheck_SecretFile(t *testing.T) {
	pe := newPolicyEnv(t)
	os.Setenv("SOAJS_GATEWAY_POLICY_SECRET", "")
	file := filepath.Join(t.TempDir(), "secret")
	_ = os.WriteFile(file, []byte("from-file\n"), 0o600)
	os.Setenv("SOAJS_GATEWAY_POLICY_SECRET_FILE", file)
	pe.serve(policyRequest("POST", "/svc/orders", "{}", nil))
	_ = os.Remove(file)
	pe.serve(policyRequest("POST", "/svc/orders", "{}", nil))
	asked := pe.check.questions()
	if len(asked) != 2 || asked[0].header.Get("x-check-secret") != "from-file" || asked[1].header.Get("x-check-secret") != "from-file" {
		t.Errorf("secret file %v", asked)
	}
}

func TestPolicyHelpers(t *testing.T) {
	apis := []interface{}{"POST /orders", "DELETE /orders/:id/", 5, "DELETE"}
	cases := []struct{ method, path, want string }{
		{"DELETE", "/Orders//9/", "DELETE /orders/:id/"},
		{"delete", "/orders/9", "DELETE /orders/:id/"},
		{"DELETE", "/orders", ""},
		{"PUT", "/orders/9", ""},
	}
	for _, c := range cases {
		if got := policyMatchAPI(c.method, c.path, apis); got != c.want {
			t.Errorf("%s %s: %q", c.method, c.path, got)
		}
	}
	if policyNormalizePath("//a//b/") != "/a/b" || policyNormalizePath("/") != "/" {
		t.Error("normalize")
	}
	if p := jsStringify(policyParamsOf("/a/:x/:y", "/a//1%2F2/3/")); p != `{"x":"1/2","y":"3"}` {
		t.Errorf("params %s", p)
	}
	if q := policySortedQuery("b=2&a=x%20y&b=1&&c"); q != "a=x+y&b=2&b=1&c=" {
		t.Errorf("sorted %s", q)
	}
	if !mcpTakesApprovalArg(newOmap()) || mcpTakesApprovalArg(newOmap().set("fields", newOmap().set(mcpApprovalArg, newOmap()))) {
		t.Error("mcpTakesApprovalArg")
	}
	if takePolicyTool(httptest.NewRequest("GET", "/", nil)) != "" {
		t.Error("no tool")
	}
}

// The MCP side: _approvalId is sent as approval-id, never in the call; the loopback headers name
// the tool; a waiting or refused call is a tool error.
func TestMCPPolicy_CallTool(t *testing.T) {
	var got *http.Request
	var gotBody string
	reply := struct {
		status int
		body   string
	}{200, `{"result":true,"data":{}}`}
	gw := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		got, gotBody = r.Clone(context.Background()), string(b)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(reply.status)
		_, _ = w.Write([]byte(reply.body))
	}))
	defer gw.Close()
	port := gw.Listener.Addr().(*net.TCPAddr).Port
	reg := &mockRegistryProxy{data: &types.RegistryData{Services: map[string]*types.ServiceConfig{"controller": {Port: port}}}}
	m := NewMCP(reg, GatewayService{Name: "controller", Version: "1"})
	tool := asOmap(mustParse(t, `{"m":"post","v":"/user/:id","fields":{"id":{"in":"params","path":["id"]},"name":{"in":"body","path":["profile","name"]}}}`))
	entry := mcpEntryRef{name: "urac_post_user_id", service: "urac", version: "2", tool: tool}
	soajsCtx := &SOAJSContext{Log: zap.NewNop(), Controller: &ControllerContext{ServiceParams: &types.ServiceParams{}}}
	config := &mcpConfig{timeout: 2 * time.Second}
	call := func(args string) *omap {
		return m.callTool(httptest.NewRequest("POST", "/soajs/mcp", nil), soajsCtx, config, entry, mustParse(t, args))
	}
	call(`{"id":"u1","name":"n","_approvalId":"ap-1"}`)
	if got.Header.Get("approval-id") != "ap-1" || gotBody != `{"profile":{"name":"n"}}` || got.URL.Path != "/urac/v2/user/u1" {
		t.Errorf("call %v %s %s", got.Header, gotBody, got.URL.Path)
	}
	inner := httptest.NewRequest("POST", "/", nil)
	inner.Header = got.Header.Clone()
	if takePolicyTool(inner) != "urac_post_user_id" {
		t.Error("the gateway takes the tool name back from its own call")
	}
	if r := jsStringify(call(`{"id":"u1","_approvalId":5}`)); r != `{"content":[{"type":"text","text":"_approvalId must be a string."}],"isError":true}` {
		t.Errorf("not a string %s", r)
	}
	call(`{"id":"u1"}`)
	if got.Header.Get("approval-id") != "" {
		t.Error("no approval id")
	}

	reply.status, reply.body = 428, `{"result":false,"errors":{"codes":[183],"details":[{"code":183,"message":"Waiting for approval."}]},"approvalId":"ap-9","retryAfter":30}`
	if r := jsStringify(call(`{"id":"u1"}`)); r != `{"content":[{"type":"text","text":"Waiting for approval from your admin. Retry this tool call with _approvalId ap-9 in 30 s."}],"structuredContent":{"approvalId":"ap-9","retryAfter":30},"isError":true}` {
		t.Errorf("pending %s", r)
	}
	reply.body = `{"result":false,"errors":{"codes":[183]},"approvalId":"ap-9","retryAfter":null}`
	if r := jsStringify(call(`{"id":"u1"}`)); !strings.Contains(r, "_approvalId ap-9 later.") {
		t.Errorf("pending, no retryAfter %s", r)
	}
	reply.status, reply.body = 403, `{"result":false,"errors":{"codes":[184],"details":[{"code":184,"message":"Over the limit."}]}}`
	if r := jsStringify(call(`{"id":"u1"}`)); r != `{"content":[{"type":"text","text":"Refused by the policy check: Over the limit."}],"isError":true}` {
		t.Errorf("deny %s", r)
	}
	reply.status, reply.body = 428, `{"result":false,"errors":{"codes":[182],"details":[{"code":182,"message":"Idempotency-Key header is required for this API."}]}}`
	if r := call(`{"id":"u1"}`); r.has("structuredContent") || !strings.Contains(jsStringify(r), "Idempotency-Key") {
		t.Errorf("an idempotency 428 is not an approval %s", jsStringify(r))
	}
}

func mustParse(t *testing.T, s string) interface{} {
	t.Helper()
	v, err := parseJSON([]byte(s))
	if err != nil {
		t.Fatal(err)
	}
	return v
}

func TestMCPPolicy_ListToolsArg(t *testing.T) {
	reg := &types.RegistryData{CustomRegistry: map[string]interface{}{"gateway": map[string]interface{}{"value": map[string]interface{}{
		"policyCheck": map[string]interface{}{"enabled": true, "url": "http://127.0.0.1:1/check", "services": map[string]interface{}{
			"urac": map[string]interface{}{"apis": []interface{}{"DELETE /user/:id", "GET /users"}},
		}},
	}}}}
	if !policyMarks(reg, "urac", "DELETE", "/user/:id") || !policyMarks(reg, "urac", "GET", "/users") || policyMarks(reg, "urac", "POST", "/user/:id") || policyMarks(reg, "other", "GET", "/users") {
		t.Error("marked tools")
	}
	reg.CustomRegistry["gateway"].(map[string]interface{})["value"].(map[string]interface{})["policyCheck"].(map[string]interface{})["services"] = map[string]interface{}{"urac": map[string]interface{}{}}
	if !policyMarks(reg, "urac", "POST", "/anything") {
		t.Error("no apis: every API")
	}
	reg.CustomRegistry["gateway"].(map[string]interface{})["value"].(map[string]interface{})["policyCheck"].(map[string]interface{})["enabled"] = false
	if policyMarks(reg, "urac", "POST", "/anything") {
		t.Error("off")
	}
}
