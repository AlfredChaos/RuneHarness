package gateway

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"runeharness/internal/agent"
	"runeharness/internal/runner"
)

type fakePushDevices struct {
	rows map[string]map[string]string // tenant -> token -> platform
}

func newFakePushDevices() *fakePushDevices {
	return &fakePushDevices{rows: map[string]map[string]string{}}
}

func (f *fakePushDevices) UpsertPushDevice(ctx context.Context, tenant, platform, token string) error {
	if f.rows[tenant] == nil {
		f.rows[tenant] = map[string]string{}
	}
	f.rows[tenant][token] = platform
	return nil
}

func (f *fakePushDevices) DeletePushDevice(ctx context.Context, tenant, token string) error {
	delete(f.rows[tenant], token)
	return nil
}

func newPushServer(t *testing.T) (*httptest.Server, *fakePushDevices) {
	t.Helper()
	toks, err := StaticTokens("tk1=local:alice,tk2=other:bob")
	if err != nil {
		t.Fatal(err)
	}
	fake := newFakePushDevices()
	srv := NewServer(&runner.Manager{}, StaticAuth(toks), &fakeStore{msgs: map[string][]agent.Message{}}, "bear")
	srv.Push = fake
	return httptest.NewServer(srv), fake
}

func deleteJSONAs(t *testing.T, url, token, body string) (int, map[string]any) {
	t.Helper()
	req, _ := http.NewRequest("DELETE", url, strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	var out map[string]any
	_ = json.NewDecoder(res.Body).Decode(&out)
	return res.StatusCode, out
}

func TestPushDeviceRegisterIdempotentAndTenantScoped(t *testing.T) {
	ts, fake := newPushServer(t)
	defer ts.Close()

	code, out := postJSONAs(t, ts.URL+"/v1/push/device", "tk1",
		`{"platform":"android","token":"ExponentPushToken[abc]"}`)
	if code != 200 || out["ok"] != true {
		t.Fatalf("register = %d %v", code, out)
	}
	// 重复注册（含 platform 缺省）幂等：同租户仍只有一条。
	for range 2 {
		code, _ = postJSONAs(t, ts.URL+"/v1/push/device", "tk1", `{"token":"ExponentPushToken[abc]"}`)
		if code != 200 {
			t.Fatalf("repeat register = %d", code)
		}
	}
	if got := fake.rows["local"]["ExponentPushToken[abc]"]; got != "android" {
		t.Fatalf("local token platform = %q, want android (all=%v)", got, fake.rows)
	}
	if len(fake.rows["local"]) != 1 {
		t.Fatalf("local token count = %d, want 1", len(fake.rows["local"]))
	}
	// 另一 token（不同租户）不得混入 local。
	if _, ok := fake.rows["other"]["ExponentPushToken[abc]"]; ok {
		t.Fatal("unexpected other tenant row before register")
	}
	code, _ = postJSONAs(t, ts.URL+"/v1/push/device", "tk2",
		`{"platform":"android","token":"ExponentPushToken[abc]"}`)
	if code != 200 || len(fake.rows["other"]) != 1 {
		t.Fatalf("other tenant register code=%d rows=%v", code, fake.rows)
	}
}

func TestPushDeviceRegisterValidationAuthAndUnavailable(t *testing.T) {
	ts, _ := newPushServer(t)
	defer ts.Close()

	if code, _ := postJSONAs(t, ts.URL+"/v1/push/device", "bad-token", `{"token":"x"}`); code != 401 {
		t.Fatalf("bad auth = %d, want 401", code)
	}
	for _, body := range []string{`{"platform":"android"}`, `{"token":""}`, `{"token":"a b"}`, `{"platform":"windows","token":"x"}`, `{bad`} {
		if code, _ := postJSONAs(t, ts.URL+"/v1/push/device", "tk1", body); code != 400 {
			t.Fatalf("body %s => %d, want 400", body, code)
		}
	}
	// Push 能力面未装配时 501。
	toks, _ := StaticTokens("tk1=local:alice")
	srv := NewServer(&runner.Manager{}, StaticAuth(toks), &fakeStore{msgs: map[string][]agent.Message{}}, "bear")
	ts2 := httptest.NewServer(srv)
	defer ts2.Close()
	if code, _ := postJSONAs(t, ts2.URL+"/v1/push/device", "tk1", `{"token":"x"}`); code != 501 {
		t.Fatalf("nil push = %d, want 501", code)
	}
}

func TestPushDeviceUnregister(t *testing.T) {
	ts, fake := newPushServer(t)
	defer ts.Close()
	if code, _ := postJSONAs(t, ts.URL+"/v1/push/device", "tk1", `{"token":"tok1"}`); code != 200 {
		t.Fatalf("register = %d", code)
	}
	if code, _ := postJSONAs(t, ts.URL+"/v1/push/device", "tk1", `{"token":"tok2"}`); code != 200 {
		t.Fatalf("register = %d", code)
	}
	code, out := deleteJSONAs(t, ts.URL+"/v1/push/device", "tk1", `{"token":"tok1"}`)
	if code != 200 || out["ok"] != true {
		t.Fatalf("delete = %d %v", code, out)
	}
	if _, ok := fake.rows["local"]["tok1"]; ok {
		t.Fatal("tok1 should be deleted")
	}
	if _, ok := fake.rows["local"]["tok2"]; !ok {
		t.Fatal("tok2 must survive")
	}
	// 幂等：再删一次仍 200。
	if code, _ := deleteJSONAs(t, ts.URL+"/v1/push/device", "tk1", `{"token":"tok1"}`); code != 200 {
		t.Fatalf("second delete = %d, want 200", code)
	}
	// 缺 token 400。
	if code, _ := deleteJSONAs(t, ts.URL+"/v1/push/device", "tk1", `{}`); code != 400 {
		t.Fatalf("delete without token = %d, want 400", code)
	}
}
