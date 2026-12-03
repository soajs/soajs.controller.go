package middleware

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/soajs/soajs.controller.go/pkg/types"
	"go.mongodb.org/mongo-driver/bson"
	drv "go.mongodb.org/mongo-driver/mongo"
	"go.mongodb.org/mongo-driver/mongo/options"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
)

// strategiesRegistry: the environment's strategies, the custom registry's traffic.throttling.
func strategiesRegistry(throttling map[string]interface{}) *mockRegistryProxy {
	return &mockRegistryProxy{data: &types.RegistryData{
		ServiceConfig: &types.GlobalServiceConfig{Throttling: map[string]interface{}{
			"publicAPIStrategy":  "default",
			"privateAPIStrategy": "heavy",
			"default":            map[string]interface{}{"type": 1.0, "window": 60000.0, "limit": 1.0, "retries": 0.0, "delay": 10.0},
			"heavy":              map[string]interface{}{"type": 1.0, "window": 60000.0, "limit": 1.0, "retries": 0.0, "delay": 10.0},
			"loginNjoin":         map[string]interface{}{"type": 1.0, "window": 60000.0, "limit": 3.0, "retries": 0.0, "delay": 10.0},
			"registerCap":        map[string]interface{}{"type": 0.0, "window": 60000.0, "limit": 2.0, "retries": 0.0, "delay": 10.0},
		}},
		CustomRegistry: map[string]interface{}{"gateway": map[string]interface{}{"value": map[string]interface{}{"traffic": map[string]interface{}{
			"throttling": throttling,
		}}}},
	}}
}

type strategyCall struct {
	tenant, ip, api string
	private         bool
}

// strategiesRun sends the calls of the authenticator service through one Traffic, the statuses in order.
func strategiesRun(t *testing.T, reg *mockRegistryProxy, models map[string]ThrottlingModel, logger *zap.Logger, calls ...strategyCall) []int {
	t.Helper()
	traffic := Traffic(reg, models, logger)
	var out []int
	for _, c := range calls {
		c := c
		setup := func(next http.Handler) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				ctx := GetSOAJSContext(r.Context())
				ctx.Tenant = &types.Tenant{ID: c.tenant}
				ctx.Controller.ServiceParams.URLInfo = &types.URLInfo{ServiceName: "authenticator", ServicePath: c.api}
				ctx.Controller.ServiceParams.IsAPIPublic = !c.private
				next.ServeHTTP(w, r)
			})
		}
		handler := Context(zap.NewNop(), "test")(setup(traffic(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(299)
		}))))
		req := httptest.NewRequest("GET", "/authenticator"+c.api, nil)
		ip := c.ip
		if ip == "" {
			ip = "10.0.0.1"
		}
		req.RemoteAddr = ip + ":1000"
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		out = append(out, rec.Code)
	}
	return out
}

func repeat(c strategyCall, n int) []strategyCall {
	out := make([]strategyCall, n)
	for i := range out {
		out[i] = c
	}
	return out
}

func sameCodes(t *testing.T, what string, got []int, want ...int) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("%s: %v, want %v", what, got, want)
	}
	for i := range got {
		if got[i] != want[i] {
			t.Fatalf("%s: %v, want %v", what, got, want)
		}
	}
}

func list(entries ...map[string]interface{}) map[string]interface{} {
	out := make([]interface{}, len(entries))
	for i, e := range entries {
		out[i] = e
	}
	return map[string]interface{}{"authenticator": out}
}

func entry(key, strategy string, apis ...string) map[string]interface{} {
	e := map[string]interface{}{key: strategy}
	if apis != nil {
		a := make([]interface{}, len(apis))
		for i, s := range apis {
			a[i] = s
		}
		e["apis"] = a
	}
	return e
}

const pub, priv = "publicAPIStrategy", "privateAPIStrategy"

func TestTraffic_Strategies_OneEntryForBothApis(t *testing.T) {
	reg := strategiesRegistry(list(entry(pub, "loginNjoin", "/login", "/login/register")))
	models := memoryModels()
	sameCodes(t, "register", strategiesRun(t, reg, models, zap.NewNop(), repeat(strategyCall{tenant: "t1", api: "/login/register"}, 2)...), 299, 299)
	sameCodes(t, "login shares the count", strategiesRun(t, reg, models, zap.NewNop(), repeat(strategyCall{tenant: "t1", api: "/login"}, 2)...), 299, 429)
	sameCodes(t, "another ip", strategiesRun(t, reg, models, zap.NewNop(), strategyCall{tenant: "t1", api: "/login/register", ip: "10.0.0.2"}), 299)
}

func TestTraffic_Strategies_TwoEntriesCountedSeparately(t *testing.T) {
	reg := strategiesRegistry(list(entry(pub, "registerCap", "/login/register"), entry(pub, "loginNjoin", "/login")))
	models := memoryModels()
	// registerCap: 2 for the tenant, whatever the ip
	sameCodes(t, "registerCap by tenant", strategiesRun(t, reg, models, zap.NewNop(),
		strategyCall{tenant: "t1", api: "/login/register", ip: "10.0.0.1"},
		strategyCall{tenant: "t1", api: "/login/register", ip: "10.0.0.2"},
		strategyCall{tenant: "t1", api: "/login/register", ip: "10.0.0.3"}), 299, 299, 429)
	// loginNjoin from the same ip has its own 3
	sameCodes(t, "loginNjoin by ip", strategiesRun(t, reg, models, zap.NewNop(), repeat(strategyCall{tenant: "t1", api: "/login"}, 4)...), 299, 299, 299, 429)
	sameCodes(t, "another tenant", strategiesRun(t, reg, models, zap.NewNop(), strategyCall{tenant: "t2", api: "/login/register"}), 299)
}

func TestTraffic_Strategies_SameTypeDoNotShare(t *testing.T) {
	reg := strategiesRegistry(list(entry(pub, "loginNjoin", "/login"), entry(pub, "default", "/logout")))
	models := memoryModels()
	sameCodes(t, "login", strategiesRun(t, reg, models, zap.NewNop(), repeat(strategyCall{tenant: "t1", api: "/login"}, 3)...), 299, 299, 299)
	sameCodes(t, "logout", strategiesRun(t, reg, models, zap.NewNop(), repeat(strategyCall{tenant: "t1", api: "/logout"}, 2)...), 299, 429)
}

func TestTraffic_Strategies_FirstMatchNoApisAndFallback(t *testing.T) {
	ordered := strategiesRegistry(list(entry(pub, "loginNjoin", "/login"), entry(pub, "registerCap", "/login")))
	sameCodes(t, "first entry wins", strategiesRun(t, ordered, memoryModels(), zap.NewNop(), repeat(strategyCall{tenant: "t1", api: "/login"}, 4)...), 299, 299, 299, 429)

	catchAll := strategiesRegistry(list(entry(pub, "registerCap", "/login/register"), entry(pub, "loginNjoin")))
	models := memoryModels()
	sameCodes(t, "no apis matches every api", strategiesRun(t, catchAll, models, zap.NewNop(), repeat(strategyCall{tenant: "t1", api: "/anything"}, 4)...), 299, 299, 299, 429)
	sameCodes(t, "an earlier entry first", strategiesRun(t, catchAll, models, zap.NewNop(), repeat(strategyCall{tenant: "t1", api: "/login/register"}, 3)...), 299, 299, 429)

	two := strategiesRegistry(list(entry(pub, "registerCap", "/login/register"), entry(pub, "loginNjoin", "/login")))
	sameCodes(t, "no entry: the default", strategiesRun(t, two, memoryModels(), zap.NewNop(), repeat(strategyCall{tenant: "t1", api: "/other"}, 2)...), 299, 429)
	empty := strategiesRegistry(map[string]interface{}{"authenticator": []interface{}{}})
	sameCodes(t, "an empty list: the default", strategiesRun(t, empty, memoryModels(), zap.NewNop(), repeat(strategyCall{tenant: "t1", api: "/login"}, 2)...), 299, 429)
}

func TestTraffic_Strategies_PublicAndPrivate(t *testing.T) {
	reg := strategiesRegistry(list(entry(priv, "registerCap", "/login"), entry(pub, "loginNjoin", "/login")))
	models := memoryModels()
	sameCodes(t, "public skips the private entry", strategiesRun(t, reg, models, zap.NewNop(), repeat(strategyCall{tenant: "t1", api: "/login"}, 4)...), 299, 299, 299, 429)
	sameCodes(t, "private", strategiesRun(t, reg, models, zap.NewNop(), repeat(strategyCall{tenant: "t1", api: "/login", private: true}, 3)...), 299, 299, 429)
	sameCodes(t, "private default", strategiesRun(t, reg, memoryModels(), zap.NewNop(), repeat(strategyCall{tenant: "t2", api: "/other", private: true}, 2)...), 299, 429)
}

func TestTraffic_Strategies_NullAndUnknown(t *testing.T) {
	core, logs := observer.New(zap.ErrorLevel)
	logger := zap.New(core)
	off := strategiesRegistry(map[string]interface{}{"authenticator": []interface{}{map[string]interface{}{pub: nil, "apis": []interface{}{"/login"}}}})
	sameCodes(t, "null is off", strategiesRun(t, off, memoryModels(), logger, repeat(strategyCall{tenant: "t1", api: "/login"}, 3)...), 299, 299, 299)
	if logs.Len() != 0 {
		t.Fatalf("null logs nothing: %v", logs.All())
	}
	unknown := strategiesRegistry(list(entry(pub, "nope", "/login")))
	sameCodes(t, "unknown: no throttling", strategiesRun(t, unknown, memoryModels(), logger, repeat(strategyCall{tenant: "t1", api: "/login"}, 3)...), 299, 299, 299)
	if logs.Len() != 1 || !strings.Contains(logs.All()[0].Message, "[nope]") {
		t.Fatalf("said once at error: %v", logs.All())
	}
}

func TestTraffic_Strategies_ObjectFormUnchanged(t *testing.T) {
	reg := strategiesRegistry(map[string]interface{}{"authenticator": map[string]interface{}{pub: "loginNjoin", "apis": []interface{}{"/login"}}})
	models := memoryModels()
	sameCodes(t, "listed", strategiesRun(t, reg, models, zap.NewNop(), repeat(strategyCall{tenant: "t1", api: "/login"}, 4)...), 299, 299, 299, 429)
	sameCodes(t, "not listed: default", strategiesRun(t, reg, models, zap.NewNop(), repeat(strategyCall{tenant: "t1", api: "/other"}, 2)...), 299, 429)
	noApis := strategiesRegistry(map[string]interface{}{"authenticator": map[string]interface{}{pub: "loginNjoin"}})
	sameCodes(t, "no apis", strategiesRun(t, noApis, memoryModels(), zap.NewNop(), repeat(strategyCall{tenant: "t1", api: "/x"}, 4)...), 299, 299, 299, 429)
}

func TestMatchThrottlingEntry(t *testing.T) {
	entries := []interface{}{nil, "x", map[string]interface{}{priv: "a"}, map[string]interface{}{pub: "b", "apis": []interface{}{"/b"}}, map[string]interface{}{pub: "c"}}
	if e := matchThrottlingEntry(entries, pub, "/b"); e == nil || e[pub] != "b" {
		t.Errorf("listed api: %v", e)
	}
	if e := matchThrottlingEntry(entries, pub, "/z"); e == nil || e[pub] != "c" {
		t.Errorf("no apis: %v", e)
	}
	if e := matchThrottlingEntry(entries, priv, "/z"); e == nil || e[priv] != "a" {
		t.Errorf("private: %v", e)
	}
	if e := matchThrottlingEntry(nil, pub, "/z"); e != nil {
		t.Errorf("none: %v", e)
	}
}

func TestCounterL1(t *testing.T) {
	k := trafficKey{l1: "t1", l2: "ip"}
	if got := counterL1(throttlingStrategy{name: "registerCap"}, k); got != "registerCap\x00t1" {
		t.Errorf("%q", got)
	}
	if got := counterL1(throttlingStrategy{}, k); got != "t1" {
		t.Errorf("no name: %q", got)
	}
}

// The mongo model with the unique {l1, l2} index older versions created (MONGO_URI, default
// mongodb://127.0.0.1:27017); skipped without a MongoDB.
func TestMongoThrottling_StrategiesWithUniqueIndex(t *testing.T) {
	uri := os.Getenv("MONGO_URI")
	if uri == "" {
		uri = "mongodb://127.0.0.1:27017"
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	client, err := drv.Connect(ctx, options.Client().ApplyURI(uri).SetServerSelectionTimeout(2*time.Second))
	if err == nil {
		err = client.Ping(ctx, nil)
	}
	if err != nil {
		t.Skip("no local MongoDB: " + err.Error())
	}
	defer client.Disconnect(context.Background())
	db := client.Database("conformance_throttling_strategies_test")
	_ = db.Drop(ctx)
	defer db.Drop(context.Background())
	col := db.Collection("throttling_monitor")
	if _, err := col.Indexes().CreateOne(ctx, drv.IndexModel{Keys: bson.D{{Key: "l1", Value: 1}, {Key: "l2", Value: 1}}, Options: options.Index().SetUnique(true)}); err != nil {
		t.Fatal(err)
	}
	core, logs := observer.New(zap.ErrorLevel)
	m := NewMongoThrottling(db, zap.New(core))
	count := func(l1, l2 string) int {
		var doc struct {
			Count int `bson:"count"`
		}
		if err := col.FindOne(ctx, bson.M{"l1": l1, "l2": l2}).Decode(&doc); err != nil {
			return -1
		}
		return doc.Count
	}

	// an old document without the strategy does not block the new key
	if _, err := col.InsertOne(ctx, bson.M{"l1": "t1", "l2": "10.0.0.1", "firstReqTime": time.Now(), "count": 7}); err != nil {
		t.Fatal(err)
	}
	login := throttlingStrategy{name: "loginNjoin", perIP: true, window: 60000, limit: 3}
	k := trafficKey{l1: "t1", l2: "10.0.0.1"}
	if w := m.Get(login, k); w.Count != 0 {
		t.Fatalf("new key: %d", w.Count)
	}
	m.Increment(login, k)
	m.Increment(login, k)
	if count("loginNjoin\x00t1", "10.0.0.1") != 2 || count("t1", "10.0.0.1") != 7 {
		t.Errorf("new %d, old %d", count("loginNjoin\x00t1", "10.0.0.1"), count("t1", "10.0.0.1"))
	}

	// two per-ip strategies of the same tenant and ip, and a per-tenant one
	ingest := throttlingStrategy{name: "integrationIngest", perIP: true, window: 60000, limit: 3}
	capT := throttlingStrategy{name: "registerCap", window: 60000, limit: 3}
	k2 := trafficKey{l1: "t2", l2: "10.0.0.9"}
	m.Get(login, k2)
	m.Get(ingest, k2)
	m.Get(capT, k2)
	m.Increment(login, k2)
	m.Increment(ingest, k2)
	m.Increment(ingest, k2)
	m.Increment(capT, k2)
	if count("loginNjoin\x00t2", "10.0.0.9") != 1 || count("integrationIngest\x00t2", "10.0.0.9") != 2 || count("registerCap\x00t2", "_ALL_") != 1 {
		t.Errorf("separate counts: %d %d %d", count("loginNjoin\x00t2", "10.0.0.9"), count("integrationIngest\x00t2", "10.0.0.9"), count("registerCap\x00t2", "_ALL_"))
	}

	// throttling_error keeps the tenant id in l1, the strategy in staregy
	m.LogTooManyRequests(trafficKey{l1: "t3", l2: "10.0.0.1"}, "loginNjoin")
	var logged struct {
		Staregy string `bson:"staregy"`
		L1      string `bson:"l1"`
	}
	for i := 0; i < 40; i++ {
		if err := db.Collection("throttling_error").FindOne(ctx, bson.M{"l1": "t3"}).Decode(&logged); err == nil {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if logged.Staregy != "loginNjoin" || logged.L1 != "t3" {
		t.Errorf("throttling_error: %+v", logged)
	}
	for _, e := range logs.All() {
		if !strings.Contains(e.Message, "index") {
			t.Errorf("no error expected: %s", e.Message)
		}
	}
}
