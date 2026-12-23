package remotesync

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestSocketMarkFromEnv(t *testing.T) {
	t.Setenv(EnvSocketMark, "")
	if got, err := socketMarkFromEnv(); err != nil || got != 0 {
		t.Fatalf("empty mark = %d, %v", got, err)
	}
	t.Setenv(EnvSocketMark, "0x36")
	if got, err := socketMarkFromEnv(); err != nil || got != 0x36 {
		t.Fatalf("hex mark = %d, %v", got, err)
	}
	t.Setenv(EnvSocketMark, "54")
	if got, err := socketMarkFromEnv(); err != nil || got != 54 {
		t.Fatalf("dec mark = %d, %v", got, err)
	}
	t.Setenv(EnvSocketMark, "not-a-number")
	if _, err := socketMarkFromEnv(); err == nil {
		t.Fatal("expected error for invalid mark")
	}
}

func TestNewMarkedHTTPClientDisablesProxy(t *testing.T) {
	t.Setenv("HTTP_PROXY", "http://127.0.0.1:1")
	t.Setenv("HTTPS_PROXY", "http://127.0.0.1:1")
	client := newMarkedHTTPClient(0x36)
	tr, ok := client.Transport.(*http.Transport)
	if !ok {
		t.Fatalf("transport = %T", client.Transport)
	}
	if tr.Proxy != nil {
		t.Fatal("marked client must not use environment proxy")
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "ok")
	}))
	defer srv.Close()
	resp, err := client.Get(srv.URL)
	if err != nil {
		t.Fatalf("GET marked server: %v", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if string(body) != "ok" {
		t.Fatalf("body = %q", body)
	}
}

func TestNewS3RemoteRejectsInvalidSocketMark(t *testing.T) {
	t.Setenv(EnvSocketMark, "bogus")
	if _, err := NewS3Remote(context.Background(), S3Config{
		Endpoint: "https://s3.oss-cn-shenzhen.aliyuncs.com", Region: "cn-shenzhen",
		Bucket: "b", PathStyle: false, AccessKey: "ak", SecretKey: "sk",
	}); err == nil {
		t.Fatal("expected invalid socket mark error")
	}
}
