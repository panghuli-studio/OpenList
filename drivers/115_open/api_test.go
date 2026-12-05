package _115_open

import (
	"context"
	"crypto/tls"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	sdk "github.com/OpenListTeam/115-sdk-go"
	"github.com/OpenListTeam/OpenList/v4/internal/model"
	"github.com/sirupsen/logrus"
	logtest "github.com/sirupsen/logrus/hooks/test"
)

// newStallingDriver sends every 115 API call, through the client the driver uses in
// production, to a server that runs before (if not nil) and then stops responding.
func newStallingDriver(t *testing.T, before func(w http.ResponseWriter)) *Open115 {
	t.Helper()
	prevTimeout, prevHeader := apiTimeout, apiResponseHeaderTimeout
	apiTimeout, apiResponseHeaderTimeout = 500*time.Millisecond, 200*time.Millisecond
	t.Cleanup(func() { apiTimeout, apiResponseHeaderTimeout = prevTimeout, prevHeader })

	stop := make(chan struct{})
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if before != nil {
			before(w)
		}
		select {
		case <-stop:
		case <-r.Context().Done():
		}
	}))
	t.Cleanup(srv.Close)
	t.Cleanup(func() { close(stop) }) // runs before srv.Close, which waits for handlers

	rc := newAPIClient()
	tr := rc.Client().Transport.(*http.Transport)
	tr.Proxy = nil
	tr.TLSClientConfig = &tls.Config{InsecureSkipVerify: true}
	tr.DialContext = func(ctx context.Context, network, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, network, srv.Listener.Addr().String())
	}
	d := &Open115{parentPath: "/"}
	d.RootID.RootFolderID = "0"
	d.PageSize = 200
	d.client = sdk.New(sdk.WithRestyClient(rc), sdk.WithAccessToken("test"))
	return d
}

func findWarning(hook *logtest.Hook, substrings ...string) string {
	for _, e := range hook.AllEntries() {
		if e.Level != logrus.WarnLevel {
			continue
		}
		matched := true
		for _, s := range substrings {
			if !strings.Contains(e.Message, s) {
				matched = false
				break
			}
		}
		if matched {
			return e.Message
		}
	}
	return ""
}

func TestAPICallTimesOutWaitingForHeaders(t *testing.T) {
	hook := logtest.NewGlobal()
	defer hook.Reset()
	d := newStallingDriver(t, nil)

	// The deadline only keeps the test from hanging; it is longer than apiTimeout.
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	start := time.Now()
	_, err := d.List(ctx, &Obj{Fid: "0", Fc: "0"}, model.ListArgs{})
	if err == nil {
		t.Fatal("List succeeded against a server that never answers")
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("List returned after %s, want the API timeout", elapsed)
	}
	if findWarning(hook, "GET https://proapi.115.com/open/ufile/files failed after", "timeout awaiting response headers") == "" {
		t.Fatalf("no warning naming the endpoint and the header timeout, got %v", messages(hook))
	}
}

func TestAPICallTimesOutReadingBody(t *testing.T) {
	hook := logtest.NewGlobal()
	defer hook.Reset()
	d := newStallingDriver(t, func(w http.ResponseWriter) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"state":true,"code":0,"data":`))
		w.(http.Flusher).Flush()
	})

	// The deadline only keeps the test from hanging; it is longer than apiTimeout.
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	start := time.Now()
	_, err := d.Get(ctx, "/backup/backup.info")
	if err == nil {
		t.Fatal("Get succeeded against a server that stalls mid-body")
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("Get returned after %s, want the API timeout", elapsed)
	}
	if findWarning(hook, "POST https://proapi.115.com/open/folder/get_info failed after", "Client.Timeout") == "" {
		t.Fatalf("no warning naming the endpoint and the overall timeout, got %v", messages(hook))
	}
}

// shortListing reports more entries than it ever returns: the first page is full and
// every later page is empty.
type shortListing struct {
	lists atomic.Int32
}

func (f *shortListing) RoundTrip(r *http.Request) (*http.Response, error) {
	if err := r.Context().Err(); err != nil {
		return nil, err
	}
	files := []any{}
	if f.lists.Add(1) == 1 {
		files = append(files,
			map[string]any{"fid": "1", "pid": "0", "fc": "1", "fn": "a", "pc": "pc1", "fs": 1, "upt": 1700000000},
			map[string]any{"fid": "2", "pid": "0", "fc": "1", "fn": "b", "pc": "pc2", "fs": 1, "upt": 1700000000})
	}
	return jsonResponse(map[string]any{"state": true, "code": 0, "data": files, "count": 5}), nil
}

func TestListFailsOnEmptyPageBeforeCount(t *testing.T) {
	hook := logtest.NewGlobal()
	defer hook.Reset()
	f := &shortListing{}
	d := &Open115{parentPath: "/"}
	d.PageSize = 2
	d.client = sdk.New(sdk.WithAccessToken("test"))
	d.client.SetHttpClient(&http.Client{Transport: f})

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, err := d.List(ctx, &Obj{Fid: "0", Fc: "0"}, model.ListArgs{})
	if err == nil || ctx.Err() != nil {
		t.Fatalf("List = %v (ctx %v), want an error before the deadline", err, ctx.Err())
	}
	if n := f.lists.Load(); n != 2 {
		t.Fatalf("listed %d pages, want 2", n)
	}
	if findWarning(hook, "https://proapi.115.com/open/ufile/files cid=0", "offset 2, count 5") == "" {
		t.Fatalf("no warning naming the endpoint, offset and count, got %v", messages(hook))
	}
}

func messages(hook *logtest.Hook) []string {
	var out []string
	for _, e := range hook.AllEntries() {
		out = append(out, e.Message)
	}
	return out
}
