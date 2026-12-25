package alert

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestCheckAddressAndReadToken(t *testing.T) {
	if err := CheckAddress("127.0.0.1:9099"); err != nil {
		t.Fatalf("loopback rejected: %v", err)
	}
	if err := CheckAddress("1.1.1.1:9099"); err == nil {
		t.Fatal("public IP should be refused")
	}
	p := filepath.Join(t.TempDir(), "tok")
	if err := os.WriteFile(p, []byte("0123456789abcdef0123456789abcdef\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadToken(p); err == nil {
		t.Fatal("world-readable token should be refused")
	}
	if err := os.Chmod(p, 0o600); err != nil {
		t.Fatal(err)
	}
	tok, err := ReadToken(p)
	if err != nil || len(tok) != 32 {
		t.Fatalf("ReadToken = %q, %v", tok, err)
	}
	if _, err := ReadToken(t.TempDir()); err == nil {
		t.Fatal("directory token-file should be refused")
	}
}

func TestAlertServerLifecycle(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	srv := &Server{
		Token: "0123456789abcdef0123456789abcdef",
		Fork: func(context.Context) (any, error) {
			return map[string]string{"copy": "r1"}, nil
		},
		Then: func(context.Context, any) error {
			close(done)
			return nil
		},
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { _ = srv.Run(ctx, l) }()

	url := "http://" + l.Addr().String() + "/alert"
	req, _ := http.NewRequest(http.MethodPost, url, strings.NewReader(`{"status":"firing"}`))
	req.Header.Set("Authorization", "Bearer "+srv.Token)
	resp, err := http.DefaultClient.Do(req)
	if err != nil || resp.StatusCode != http.StatusAccepted {
		t.Fatalf("POST firing: resp=%v err=%v", resp, err)
	}
	resp.Body.Close()

	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("handler did not run")
	}

	req2, _ := http.NewRequest(http.MethodPost, url, strings.NewReader(`{"status":"resolved"}`))
	req2.Header.Set("Authorization", "Bearer "+srv.Token)
	resp2, err := http.DefaultClient.Do(req2)
	if err != nil || resp2.StatusCode != http.StatusOK {
		t.Fatalf("POST resolved: resp=%v err=%v", resp2, err)
	}
	var body map[string]string
	_ = json.NewDecoder(resp2.Body).Decode(&body)
	resp2.Body.Close()
	if !strings.Contains(body["ignored"], "resolved") {
		t.Fatalf("expected resolved to be ignored: %v", body)
	}
}
