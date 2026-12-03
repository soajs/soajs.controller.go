package middleware

import (
	"context"
	"errors"
	"fmt"
	"os"
	"testing"
	"time"

	"go.mongodb.org/mongo-driver/bson"
	drv "go.mongodb.org/mongo-driver/mongo"
	"go.mongodb.org/mongo-driver/mongo/options"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
)

// An index on {l1, l2} with other options (85, 86) is no error; any other error is logged at error.
func TestLogThrottlingIndex(t *testing.T) {
	cases := []struct {
		name  string
		err   error
		error bool
	}{
		{"created", nil, false},
		{"IndexOptionsConflict", drv.CommandError{Code: 85, Name: "IndexOptionsConflict", Message: "exists"}, false},
		{"IndexKeySpecsConflict", drv.CommandError{Code: 86, Name: "IndexKeySpecsConflict", Message: "exists"}, false},
		{"wrapped IndexKeySpecsConflict", fmt.Errorf("create: %w", drv.CommandError{Code: 86, Message: "exists"}), false},
		{"another command error", drv.CommandError{Code: 13, Name: "Unauthorized", Message: "not authorized"}, true},
		{"not a server error", errors.New("server selection timeout"), true},
	}
	for _, c := range cases {
		core, logs := observer.New(zapcore.DebugLevel)
		logThrottlingIndex(zap.New(core), c.err)
		errs := logs.FilterLevelExact(zapcore.ErrorLevel).Len()
		if c.error && errs != 1 {
			t.Errorf("%s: want one error log, got %d", c.name, errs)
		}
		if !c.error && errs != 0 {
			t.Errorf("%s: want no error log, got %v", c.name, logs.All())
		}
	}
}

// On a local MongoDB (MONGO_URI, default mongodb://127.0.0.1:27017): with the unique index an older
// version created, the gateway logs no error and counts; skipped without one.
func TestMongoThrottling_UniqueIndexExists(t *testing.T) {
	uri := os.Getenv("MONGO_URI")
	if uri == "" {
		uri = "mongodb://127.0.0.1:27017"
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	client, err := drv.Connect(ctx, options.Client().ApplyURI(uri).SetServerSelectionTimeout(2*time.Second))
	if err == nil {
		err = client.Ping(ctx, nil)
	}
	if err != nil {
		t.Skip("no local MongoDB: " + err.Error())
	}
	defer client.Disconnect(context.Background())
	db := client.Database("conformance_throttling_index_test")
	_ = db.Drop(ctx)
	defer db.Drop(context.Background())

	unique := drv.IndexModel{Keys: bson.D{{Key: "l1", Value: 1}, {Key: "l2", Value: 1}}, Options: options.Index().SetUnique(true)}
	if _, err := db.Collection("throttling_monitor").Indexes().CreateOne(ctx, unique); err != nil {
		t.Fatal(err)
	}
	core, logs := observer.New(zapcore.DebugLevel)
	m := NewMongoThrottling(db, zap.New(core))
	if n := logs.FilterLevelExact(zapcore.ErrorLevel).Len(); n != 0 {
		t.Fatalf("error logs: %v", logs.All())
	}
	if n := logs.FilterMessageSnippet("already exists").Len(); n != 1 {
		t.Errorf("the conflict is logged at debug: %v", logs.All())
	}
	k := trafficKey{"t1", "1.1.1.1"}
	perIP := throttlingStrategy{perIP: true, window: 60000, limit: 1}
	m.Get(perIP, k)
	m.Increment(perIP, k)
	if w := m.Get(perIP, k); w.Count != 1 {
		t.Errorf("counted: %+v", w)
	}
}
