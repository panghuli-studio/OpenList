package _115_open

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/aliyun/aliyun-oss-go-sdk/oss"
)

// fake115Listing lists dir 10; the uploaded file shows up from the listsUntilVisible+1-th call.
type fake115Listing struct {
	listsUntilVisible int32
	sha1              string
	lists             atomic.Int32
}

func (f *fake115Listing) RoundTrip(r *http.Request) (*http.Response, error) {
	if !strings.HasSuffix(r.URL.Path, "/open/ufile/files") {
		return jsonResponse(map[string]any{"state": false, "code": 1, "message": "unexpected " + r.URL.Path}), nil
	}
	files := []any{map[string]any{"fid": "12", "pid": "10", "fc": "1", "fn": "other.db.gz", "fs": 19563, "sha1": f.sha1}}
	if f.lists.Add(1) > f.listsUntilVisible {
		files = append(files, map[string]any{"fid": "11", "pid": "10", "fc": "1", "fn": "app.db.gz", "fs": 19563, "sha1": f.sha1})
	}
	return jsonResponse(map[string]any{"state": true, "code": 0, "data": files, "count": len(files)}), nil
}

var errCallbackFailed = fmt.Errorf("complete upload: %w", oss.ServiceError{StatusCode: 203, Code: "CallbackFailed"})

const uploadedSha1 = "4f6c1b0b9a1cb4c3c3d1f1a0e1b2c3d4e5f60718"

func TestIsCallbackFailed(t *testing.T) {
	if !isCallbackFailed(errCallbackFailed) {
		t.Fatal("wrapped CallbackFailed not recognized")
	}
	if isCallbackFailed(oss.ServiceError{StatusCode: 403, Code: "AccessDenied"}) || isCallbackFailed(errors.New("x")) || isCallbackFailed(nil) {
		t.Fatal("other errors must not count as CallbackFailed")
	}
}

func TestConfirmUploadedAcceptsFileThat115Lists(t *testing.T) {
	f := &fake115Listing{listsUntilVisible: 1, sha1: strings.ToUpper(uploadedSha1)}
	d := newFakeDriver(t, &fake115{})
	d.client.SetHttpClient(&http.Client{Transport: f})
	err := d.confirmUploaded(context.Background(), &Obj{Fid: "10", Fc: "0"}, "app.db.gz", 19563, uploadedSha1, errCallbackFailed)
	if err != nil {
		t.Fatalf("file listed with the uploaded sha1 must count as uploaded: %v", err)
	}
	if n := f.lists.Load(); n != 2 {
		t.Fatalf("listed %d times, want 2", n)
	}
}

func TestConfirmUploadedKeepsErrorWhenFileDiffers(t *testing.T) {
	f := &fake115Listing{sha1: "0000000000000000000000000000000000000000"}
	d := newFakeDriver(t, &fake115{})
	d.client.SetHttpClient(&http.Client{Transport: f})
	err := d.confirmUploaded(context.Background(), &Obj{Fid: "10", Fc: "0"}, "app.db.gz", 19563, uploadedSha1, errCallbackFailed)
	if !errors.Is(err, errCallbackFailed) {
		t.Fatalf("got %v, want the upload error", err)
	}
	if n := f.lists.Load(); n != int32(len(parentListRetryDelays)+1) {
		t.Fatalf("listed %d times, want %d", n, len(parentListRetryDelays)+1)
	}
}

func TestConfirmUploadedKeepsErrorWhenFileMissing(t *testing.T) {
	f := &fake115Listing{listsUntilVisible: 1000, sha1: uploadedSha1}
	d := newFakeDriver(t, &fake115{})
	d.client.SetHttpClient(&http.Client{Transport: f})
	err := d.confirmUploaded(context.Background(), &Obj{Fid: "10", Fc: "0"}, "app.db.gz", 19563, uploadedSha1, errCallbackFailed)
	if !errors.Is(err, errCallbackFailed) {
		t.Fatalf("got %v, want the upload error", err)
	}
}
