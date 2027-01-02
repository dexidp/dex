package etcd

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"strings"
	"testing"
	"time"

	"go.etcd.io/etcd/api/v3/mvccpb"
	clientv3 "go.etcd.io/etcd/client/v3"
)

type fakeGCKV struct {
	clientv3.KV
	items   map[string][]byte
	delErrs map[string]error
	deleted []string
}

func (f *fakeGCKV) Get(_ context.Context, key string, _ ...clientv3.OpOption) (*clientv3.GetResponse, error) {
	var kvs []*mvccpb.KeyValue
	for k, v := range f.items {
		if strings.HasPrefix(k, key) {
			kvs = append(kvs, &mvccpb.KeyValue{Key: []byte(k), Value: v})
		}
	}
	return &clientv3.GetResponse{Kvs: kvs, Count: int64(len(kvs))}, nil
}

func (f *fakeGCKV) Delete(_ context.Context, key string, _ ...clientv3.OpOption) (*clientv3.DeleteResponse, error) {
	f.deleted = append(f.deleted, key)
	if err, ok := f.delErrs[key]; ok {
		return nil, err
	}
	if _, ok := f.items[key]; !ok {
		return &clientv3.DeleteResponse{Deleted: 0}, nil
	}
	delete(f.items, key)
	return &clientv3.DeleteResponse{Deleted: 1}, nil
}

func mustJSON(t *testing.T, v any) []byte {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestGarbageCollectContinuesAndCountsOnlyDeleted(t *testing.T) {
	now := time.Now().UTC()
	past := now.Add(-time.Minute)
	errBoom := errors.New("etcd unavailable")

	kv := &fakeGCKV{
		items: map[string][]byte{
			keyID(authRequestPrefix, "ar-fail"): mustJSON(t, AuthRequest{ID: "ar-fail", Expiry: past}),
			keyID(authCodePrefix, "ac-fail"):    mustJSON(t, AuthCode{ID: "ac-fail", Expiry: past}),
			keyID(authCodePrefix, "ac-ok"):      mustJSON(t, AuthCode{ID: "ac-ok", Expiry: past}),
			keyID(deviceRequestPrefix, "dr-ok"): mustJSON(t, DeviceRequest{UserCode: "dr-ok", Expiry: past}),
			keyID(deviceTokenPrefix, "dt-ok"):   mustJSON(t, DeviceToken{DeviceCode: "dt-ok", Expiry: past}),
			keyAuthSession("as-ok"):             mustJSON(t, AuthSession{ID: "as-ok", AbsoluteExpiry: past, IdleExpiry: past}),
		},
		delErrs: map[string]error{
			keyID(authRequestPrefix, "ar-fail"): errBoom,
			keyID(authCodePrefix, "ac-fail"):    errBoom,
		},
	}
	c := &conn{
		db:     &clientv3.Client{KV: kv},
		logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
	}

	res, err := c.GarbageCollect(context.Background(), now)
	if !errors.Is(err, errBoom) {
		t.Fatalf("expected joined delete error wrapping %v, got %v", errBoom, err)
	}
	if res.AuthRequests != 0 {
		t.Fatalf("expected AuthRequests=0 on failed delete, got %d", res.AuthRequests)
	}
	if res.AuthCodes != 1 {
		t.Fatalf("expected AuthCodes=1 (only ac-ok deleted), got %d", res.AuthCodes)
	}
	if res.DeviceRequests != 1 || res.DeviceTokens != 1 || res.AuthSessions != 1 {
		t.Fatalf("expected GC to continue through remaining kinds, got %+v", res)
	}
}

func TestGarbageCollectIgnoresConcurrentNotFound(t *testing.T) {
	now := time.Now().UTC()
	past := now.Add(-time.Minute)

	kv := &fakeGCKV{
		items: map[string][]byte{
			keyID(authRequestPrefix, "ar-gone"): mustJSON(t, AuthRequest{ID: "ar-gone", Expiry: past}),
			keyID(authCodePrefix, "ac-ok"):      mustJSON(t, AuthCode{ID: "ac-ok", Expiry: past}),
		},
		delErrs: map[string]error{},
	}
	// Simulate concurrent deletion by another replica between list and delete.
	c := &conn{
		db:     &clientv3.Client{KV: &concurrentDelKV{fakeGCKV: kv, removeBeforeDel: keyID(authRequestPrefix, "ar-gone")}},
		logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
	}

	res, err := c.GarbageCollect(context.Background(), now)
	if err != nil {
		t.Fatalf("expected nil error when another replica already deleted expired key, got %v", err)
	}
	if res.AuthRequests != 1 || res.AuthCodes != 1 {
		t.Fatalf("expected AuthRequests=1 and AuthCodes=1, got %+v", res)
	}
}

type concurrentDelKV struct {
	*fakeGCKV
	removeBeforeDel string
}

func (k *concurrentDelKV) Delete(ctx context.Context, key string, opts ...clientv3.OpOption) (*clientv3.DeleteResponse, error) {
	if key == k.removeBeforeDel {
		delete(k.items, key)
	}
	return k.fakeGCKV.Delete(ctx, key, opts...)
}
