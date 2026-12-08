package backup

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/Sh1d0w/switchboard-core/internal/backup/s3test"
)

func testClient(t *testing.T, f *s3test.Server) *Client {
	c, err := NewClient(S3Config{Endpoint: f.URL, Bucket: "bkt", Prefix: "sb", AccessKey: "AK", SecretKey: "SK", PathStyle: true})
	if err != nil {
		t.Fatal(err)
	}
	c.PartSize = 1000
	c.retry = time.Millisecond
	return c
}

func TestS3Multipart(t *testing.T) {
	f := s3test.New(t)
	c := testClient(t, f)
	ctx := context.Background()
	data := bytes.Repeat([]byte("0123456789abcdef"), 260) // 4160 bytes: 5 parts of 1000
	f.FailParts = 1                                       // the first part's first try fails
	var seen int64
	n, err := c.Put(ctx, "sb/big", bytes.NewReader(data), func(b int64) { seen = b })
	if err != nil || n != int64(len(data)) || seen != n {
		t.Fatalf("put: %d %v (progress %d)", n, err, seen)
	}
	if !bytes.Equal(f.Objects["sb/big"], data) || f.Completes != 1 {
		t.Fatal("multipart object differs")
	}
	// small: a single PUT
	if _, err := c.Put(ctx, "sb/small", strings.NewReader("hi"), nil); err != nil || string(f.Objects["sb/small"]) != "hi" {
		t.Fatalf("small put: %v", err)
	}
	rc, size, err := c.Get(ctx, "sb/big")
	if err != nil || size != int64(len(data)) {
		t.Fatalf("get: %v %d", err, size)
	}
	got, _ := io.ReadAll(rc)
	rc.Close()
	if !bytes.Equal(got, data) {
		t.Fatal("get differs")
	}
	for i := range 5 {
		f.Objects[fmt.Sprintf("sb/x%d", i)] = []byte("x")
	}
	objs, err := c.List(ctx, "sb/")
	if err != nil || len(objs) != 7 {
		t.Fatalf("list (paged): %d %v", len(objs), err)
	}
	if err := c.Delete(ctx, "sb/big"); err != nil || f.Objects["sb/big"] != nil {
		t.Fatalf("delete: %v", err)
	}
	if err := c.Test(ctx); err != nil {
		t.Fatalf("test: %v", err)
	}
}

// A failing upload is aborted, so no parts are left behind.
func TestS3MultipartAbort(t *testing.T) {
	f := s3test.New(t)
	c := testClient(t, f)
	f.FailParts = 100
	_, err := c.Put(context.Background(), "sb/big", bytes.NewReader(make([]byte, 3500)), nil)
	if err == nil || !strings.Contains(err.Error(), "InternalError") {
		t.Fatalf("got %v", err)
	}
	if f.Aborted != 1 || len(f.Uploads) != 0 {
		t.Fatalf("aborted %d, open uploads %d", f.Aborted, len(f.Uploads))
	}
	// a reader failing midway aborts too
	f.FailParts = 0
	_, err = c.Put(context.Background(), "sb/big", io.MultiReader(bytes.NewReader(make([]byte, 1500)), errReader{}), nil)
	if err == nil || f.Aborted != 2 {
		t.Fatalf("reader failure: %v, aborted %d", err, f.Aborted)
	}
}

type errReader struct{}

func (errReader) Read([]byte) (int, error) { return 0, fmt.Errorf("source broke") }

func TestS3Errors(t *testing.T) {
	f := s3test.New(t)
	c, _ := NewClient(S3Config{Endpoint: f.URL, Bucket: "bkt", AccessKey: "WRONG", SecretKey: "SK", PathStyle: true})
	c.retry = time.Millisecond
	err := c.Test(context.Background())
	if err == nil || !strings.Contains(err.Error(), "AccessDenied") || strings.Contains(err.Error(), "SK") {
		t.Fatalf("got %v", err)
	}
}

func TestS3ConfigChecks(t *testing.T) {
	bad := []S3Config{
		{Endpoint: "http://s3.example.com", Bucket: "bk1", AccessKey: "a", SecretKey: "b"}, // plain http on the internet
		{Endpoint: "https://s3.example.com/path", Bucket: "bk1", AccessKey: "a", SecretKey: "b"},
		{Endpoint: "https://s3.example.com", Bucket: "B", AccessKey: "a", SecretKey: "b"},
		{Endpoint: "https://s3.example.com", Bucket: "bk1", AccessKey: "", SecretKey: "b"},
		{Endpoint: "https://u:p@s3.example.com", Bucket: "bk1", AccessKey: "a", SecretKey: "b"},
	}
	for _, c := range bad {
		if err := c.Normalize(); err == nil {
			t.Errorf("accepted %+v", c)
		}
	}
	good := S3Config{Endpoint: "http://192.168.1.5:9000/", Bucket: "bk1", Prefix: "/a/b/", AccessKey: "a", SecretKey: "b"}
	if err := good.Normalize(); err != nil || good.Prefix != "a/b/" || good.Region != "us-east-1" {
		t.Fatalf("%v %+v", err, good)
	}
	vh, _ := NewClient(S3Config{Endpoint: "https://s3.eu-central-1.amazonaws.com", Bucket: "bk1", AccessKey: "a", SecretKey: "b"})
	if u := vh.url("p/k", nil).String(); u != "https://bk1.s3.eu-central-1.amazonaws.com/p/k" {
		t.Fatal(u)
	}
}

func TestNames(t *testing.T) {
	at := time.Date(2026, 11, 28, 9, 5, 7, 0, time.UTC)
	n := ObjectName(at, 12, "0.1.0.r57.g1e2/76b0")
	if n != "switchboard-20261128T090507Z-s12-0.1.0.r57.g1e2_76b0.sbbk" {
		t.Fatal(n)
	}
	objs := []Object{
		{Key: "p/" + ObjectName(at, 12, "a"), Size: 5},
		{Key: "p/" + ObjectName(at.Add(time.Hour), 12, "a"), Size: 6},
		{Key: "p/" + ObjectName(at.Add(-time.Hour), 11, "a"), Size: 7},
		{Key: "p/other.txt"},
		{Key: "p/sub/" + ObjectName(at, 12, "a")},
	}
	l := Backups(objs, "p/")
	if len(l) != 3 || l[0].Size != 6 || l[2].Schema != 11 {
		t.Fatalf("%+v", l)
	}
	if ex := Expired(l, 2); len(ex) != 1 || ex[0].Size != 7 {
		t.Fatalf("%+v", ex)
	}
}

// A completed upload whose answer was lost is retried, gets NoSuchUpload, and is then found
// stored: a success, not a failed backup.
func TestS3LostCompleteAnswer(t *testing.T) {
	f := s3test.New(t)
	c := testClient(t, f)
	f.LoseComplete = true
	data := bytes.Repeat([]byte("x"), 2500)
	if n, err := c.Put(context.Background(), "sb/big", bytes.NewReader(data), nil); err != nil || n != 2500 {
		t.Fatalf("%d %v", n, err)
	}
	if got, _ := f.Get("sb/big"); !bytes.Equal(got, data) {
		t.Fatal("object differs")
	}
}
