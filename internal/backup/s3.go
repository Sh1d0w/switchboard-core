package backup

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// A small client for S3-compatible storage (AWS S3, Cloudflare R2, Backblaze B2, MinIO,
// Wasabi…): put (multipart for large objects), get (streamed), list, delete. Every request
// is signed with SigV4 and its payload hash; the secret key never leaves this process.

// S3Config is where backups go.
type S3Config struct {
	Endpoint  string `json:"endpoint"` // https://s3.eu-central-1.amazonaws.com, https://<account>.r2.cloudflarestorage.com, http://10.0.0.5:9000
	Region    string `json:"region"`   // us-east-1 when empty; "auto" for R2
	Bucket    string `json:"bucket"`
	Prefix    string `json:"prefix"` // a "folder" in the bucket, e.g. switchboard/
	AccessKey string `json:"access_key"`
	SecretKey string `json:"secret_key"`
	PathStyle bool   `json:"path_style"` // endpoint/bucket/key instead of bucket.endpoint/key (MinIO, most self-hosted)
}

var (
	bucketRe = regexp.MustCompile(`^[a-z0-9][a-z0-9.-]{1,61}[a-z0-9]$`)
	regionRe = regexp.MustCompile(`^[a-z0-9-]{1,40}$`)
)

// Normalize trims the settings and checks them.
func (c *S3Config) Normalize() error {
	c.Endpoint = strings.TrimRight(strings.TrimSpace(c.Endpoint), "/")
	c.Region = strings.TrimSpace(c.Region)
	c.Bucket = strings.TrimSpace(c.Bucket)
	c.Prefix = strings.Trim(strings.TrimSpace(c.Prefix), "/")
	c.AccessKey = strings.TrimSpace(c.AccessKey)
	c.SecretKey = strings.TrimSpace(c.SecretKey)
	if c.Endpoint != "" && !strings.Contains(c.Endpoint, "://") {
		c.Endpoint = "https://" + c.Endpoint
	}
	if c.Region == "" {
		c.Region = "us-east-1"
	}
	if c.Prefix != "" {
		c.Prefix += "/"
	}
	u, err := url.Parse(c.Endpoint)
	switch {
	case c.Endpoint == "" || err != nil || u.Host == "" || (u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.User != nil:
		return errors.New("enter the storage's endpoint, like https://s3.eu-central-1.amazonaws.com")
	case u.Scheme != "https" && u.Scheme != "http":
		return errors.New("the endpoint must be an https:// address")
	case u.Scheme == "http" && !privateHost(u.Hostname()):
		return errors.New("use https for storage outside your network (plain http is only for this computer, your LAN or mesh)")
	case !bucketRe.MatchString(c.Bucket) || strings.Contains(c.Bucket, ".."):
		return errors.New("enter a bucket name (3 to 63 lower-case letters, digits, dots and dashes)")
	case len(c.Prefix) > 512 || strings.ContainsAny(c.Prefix, "\x00\r\n\\") || strings.Contains(c.Prefix, "//"):
		return errors.New("the folder (prefix) has characters that can't be used")
	case !regionRe.MatchString(c.Region):
		return errors.New("the region looks wrong (like us-east-1, or auto for R2)")
	case c.AccessKey == "" || c.SecretKey == "":
		return errors.New("enter the access key and its secret")
	case len(c.AccessKey) > 256 || len(c.SecretKey) > 256 || strings.ContainsAny(c.AccessKey, " /\r\n"):
		return errors.New("the access key looks wrong")
	}
	return nil
}

// privateHost: this computer, a private or mesh (CGNAT) address, or a local name.
func privateHost(h string) bool {
	if h == "localhost" || strings.HasSuffix(h, ".local") || strings.HasSuffix(h, ".lan") || strings.HasSuffix(h, ".home.arpa") || strings.HasSuffix(h, ".ts.net") || !strings.Contains(h, ".") && net.ParseIP(h) == nil {
		return true
	}
	ip := net.ParseIP(h)
	if ip == nil {
		return false
	}
	_, cgnat, _ := net.ParseCIDR("100.64.0.0/10")
	return ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast() || cgnat.Contains(ip)
}

// Where shows the destination without credentials.
func (c S3Config) Where() string {
	u, _ := url.Parse(c.Endpoint)
	host := c.Endpoint
	if u != nil {
		host = u.Host
	}
	return c.Bucket + "/" + c.Prefix + " at " + host
}

// Client talks to one bucket.
type Client struct {
	cfg      S3Config
	hc       *http.Client
	sig      signer
	now      func() time.Time
	PartSize int           // bytes per part of a multipart upload (16 MiB)
	retry    time.Duration // the first wait before trying a failed request again
}

func NewClient(cfg S3Config) (*Client, error) {
	if err := cfg.Normalize(); err != nil {
		return nil, err
	}
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.ResponseHeaderTimeout = 2 * time.Minute
	return &Client{
		cfg: cfg,
		hc: &http.Client{Transport: tr, CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse // a redirect means the wrong region or endpoint: say so
		}},
		sig:      signer{accessKey: cfg.AccessKey, secretKey: cfg.SecretKey, region: cfg.Region, service: "s3"},
		now:      time.Now,
		PartSize: 16 << 20,
		retry:    2 * time.Second,
	}, nil
}

func (c *Client) Config() S3Config { return c.cfg }

func (c *Client) url(key string, q url.Values) *url.URL {
	u, _ := url.Parse(c.cfg.Endpoint)
	p := "/" + key
	if c.cfg.PathStyle {
		p = "/" + c.cfg.Bucket + "/" + key
	} else {
		u.Host = c.cfg.Bucket + "." + u.Host
	}
	if key == "" && c.cfg.PathStyle {
		p = "/" + c.cfg.Bucket
	}
	u.Path = p
	u.RawPath = uriEncodePath(p) // sent exactly as signed
	u.RawQuery = canonicalQuery(q)
	return u
}

// S3Error is an error the storage answered with.
type S3Error struct {
	Status  int
	Code    string `xml:"Code"`
	Message string `xml:"Message"`
	Region  string // the bucket's region, when the storage said
}

func (e *S3Error) Error() string {
	var hint string
	switch {
	case e.Region != "":
		hint = " (the bucket is in region " + e.Region + ")"
	case e.Code == "SignatureDoesNotMatch":
		hint = " (check the secret key and the region)"
	case e.Code == "InvalidAccessKeyId":
		hint = " (check the access key)"
	case e.Code == "NoSuchBucket":
		hint = " (check the bucket name; create it first)"
	case e.Code == "AccessDenied":
		hint = " (the key needs to list, read, write and delete in this bucket)"
	case e.Status >= 300 && e.Status < 400:
		hint = " (the storage redirected: check the endpoint, the region and path-style addressing)"
	}
	msg := e.Code
	if msg == "" {
		msg = http.StatusText(e.Status)
	}
	if e.Message != "" {
		msg += ": " + e.Message
	}
	return fmt.Sprintf("storage: %s (HTTP %d)%s", msg, e.Status, hint)
}

func readError(resp *http.Response) error {
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	e := &S3Error{Status: resp.StatusCode, Region: resp.Header.Get("X-Amz-Bucket-Region")}
	_ = xml.Unmarshal(b, e)
	if len(e.Message) > 300 {
		e.Message = e.Message[:300]
	}
	return e
}

// do sends a signed request with a body held in memory, retrying network failures and
// server errors twice. The caller closes the response body.
func (c *Client) do(ctx context.Context, method, key string, q url.Values, body []byte, hdr http.Header) (*http.Response, error) {
	sum := sha256.Sum256(body)
	payload := hex.EncodeToString(sum[:])
	if body == nil {
		payload = emptySHA256
	}
	var lastErr error
	for attempt := range 3 {
		if attempt > 0 {
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(time.Duration(attempt*attempt) * c.retry):
			}
		}
		var rd io.Reader
		if body != nil {
			rd = bytes.NewReader(body)
		}
		req, err := http.NewRequestWithContext(ctx, method, c.url(key, q).String(), rd)
		if err != nil {
			return nil, err
		}
		for k, v := range hdr {
			req.Header[k] = v
		}
		req.ContentLength = int64(len(body))
		c.sig.sign(req, payload, c.now())
		resp, err := c.hc.Do(req)
		if err != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			lastErr = fmt.Errorf("storage: %v", scrub(err))
			continue
		}
		if resp.StatusCode >= 500 || resp.StatusCode == http.StatusTooManyRequests {
			lastErr = readError(resp)
			resp.Body.Close()
			continue
		}
		if resp.StatusCode >= 300 {
			defer resp.Body.Close()
			return nil, readError(resp)
		}
		return resp, nil
	}
	return nil, lastErr
}

// scrub keeps an error short; URLs in it carry no credentials (they're in headers).
func scrub(err error) string {
	var ue *url.Error
	if errors.As(err, &ue) {
		return ue.Err.Error()
	}
	return err.Error()
}

// Put uploads r as key: one request when it is smaller than a part, a multipart upload
// otherwise (aborted on any failure). progress, when given, gets the bytes sent so far.
func (c *Client) Put(ctx context.Context, key string, r io.Reader, progress func(int64)) (int64, error) {
	buf := make([]byte, c.PartSize)
	n, err := io.ReadFull(r, buf)
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		resp, err := c.do(ctx, http.MethodPut, key, nil, buf[:n], http.Header{"Content-Type": {"application/octet-stream"}})
		if err != nil {
			return 0, err
		}
		resp.Body.Close()
		if progress != nil {
			progress(int64(n))
		}
		return int64(n), nil
	}
	if err != nil {
		return 0, err
	}
	resp, err := c.do(ctx, http.MethodPost, key, url.Values{"uploads": {""}}, nil, http.Header{"Content-Type": {"application/octet-stream"}})
	if err != nil {
		return 0, err
	}
	var init struct {
		UploadID string `xml:"UploadId"`
	}
	err = xml.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&init)
	resp.Body.Close()
	if err != nil || init.UploadID == "" {
		return 0, fmt.Errorf("storage: couldn't start the upload: %v", err)
	}
	abort := func() {
		actx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
		defer cancel()
		if resp, err := c.do(actx, http.MethodDelete, key, url.Values{"uploadId": {init.UploadID}}, nil, nil); err == nil {
			resp.Body.Close()
		}
	}
	type part struct {
		Number int    `xml:"PartNumber"`
		ETag   string `xml:"ETag"`
	}
	var parts []part
	var total int64
	for num := 1; n > 0; num++ {
		if num > 10000 {
			abort()
			return total, errors.New("the backup is too large for one upload (over 10,000 parts)")
		}
		resp, err := c.do(ctx, http.MethodPut, key, url.Values{"partNumber": {strconv.Itoa(num)}, "uploadId": {init.UploadID}}, buf[:n], nil)
		if err != nil {
			abort()
			return total, err
		}
		etag := resp.Header.Get("ETag")
		resp.Body.Close()
		if etag == "" {
			abort()
			return total, errors.New("storage: a part was stored without an ETag")
		}
		parts = append(parts, part{num, etag})
		total += int64(n)
		if progress != nil {
			progress(total)
		}
		n, err = io.ReadFull(r, buf)
		if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
			err = nil
		}
		if err != nil {
			abort()
			return total, err
		}
	}
	body, _ := xml.Marshal(struct {
		XMLName xml.Name `xml:"CompleteMultipartUpload"`
		Parts   []part   `xml:"Part"`
	}{Parts: parts})
	resp, err = c.do(ctx, http.MethodPost, key, url.Values{"uploadId": {init.UploadID}}, body, http.Header{"Content-Type": {"application/xml"}})
	var se *S3Error
	if errors.As(err, &se) && se.Code == "NoSuchUpload" && c.stored(ctx, key, total) {
		return total, nil // a retry after a completion whose answer was lost
	}
	if err != nil {
		abort()
		return total, err
	}
	defer resp.Body.Close()
	// a 200 can still carry an error (S3 decides while it answers)
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	var root struct {
		XMLName xml.Name
		Code    string `xml:"Code"`
		Message string `xml:"Message"`
	}
	if xml.Unmarshal(b, &root) == nil && root.XMLName.Local == "Error" {
		abort()
		return total, &S3Error{Status: resp.StatusCode, Code: root.Code, Message: root.Message}
	}
	return total, nil
}

// stored: the object is there with this size.
func (c *Client) stored(ctx context.Context, key string, size int64) bool {
	objs, err := c.List(ctx, key)
	return err == nil && len(objs) > 0 && objs[0].Key == key && objs[0].Size == size
}

// Get streams an object; size is its length.
func (c *Client) Get(ctx context.Context, key string) (body io.ReadCloser, size int64, err error) {
	resp, err := c.do(ctx, http.MethodGet, key, nil, nil, nil)
	if err != nil {
		return nil, 0, err
	}
	return resp.Body, resp.ContentLength, nil
}

// Object is one listed object.
type Object struct {
	Key      string    `xml:"Key"`
	Size     int64     `xml:"Size"`
	Modified time.Time `xml:"LastModified"`
}

// List lists the objects under prefix (all pages).
func (c *Client) List(ctx context.Context, prefix string) ([]Object, error) {
	var out []Object
	token := ""
	for range 1000 {
		q := url.Values{"list-type": {"2"}, "prefix": {prefix}}
		if token != "" {
			q.Set("continuation-token", token)
		}
		resp, err := c.do(ctx, http.MethodGet, "", q, nil, nil)
		if err != nil {
			return nil, err
		}
		var page struct {
			Contents  []Object `xml:"Contents"`
			Truncated bool     `xml:"IsTruncated"`
			Next      string   `xml:"NextContinuationToken"`
		}
		err = xml.NewDecoder(io.LimitReader(resp.Body, 32<<20)).Decode(&page)
		resp.Body.Close()
		if err != nil {
			return nil, fmt.Errorf("storage: unreadable list: %v", err)
		}
		out = append(out, page.Contents...)
		if !page.Truncated || page.Next == "" {
			return out, nil
		}
		token = page.Next
	}
	return out, errors.New("storage: too many objects to list")
}

func (c *Client) Delete(ctx context.Context, key string) error {
	resp, err := c.do(ctx, http.MethodDelete, key, nil, nil, nil)
	if err != nil {
		return err
	}
	resp.Body.Close()
	return nil
}

// Test checks the storage works for backups: it writes, lists, reads and deletes a small
// object under the prefix.
func (c *Client) Test(ctx context.Context) error {
	key := c.cfg.Prefix + ".switchboard-test-" + strconv.FormatInt(c.now().UnixNano(), 36)
	payload := []byte("switchboard backup test\n")
	if _, err := c.Put(ctx, key, bytes.NewReader(payload), nil); err != nil {
		return fmt.Errorf("writing: %w", err)
	}
	defer func() { _ = c.Delete(context.WithoutCancel(ctx), key) }()
	objs, err := c.List(ctx, key)
	if err != nil {
		return fmt.Errorf("listing: %w", err)
	}
	if len(objs) == 0 {
		return errors.New("listing: the test object isn't listed")
	}
	rc, _, err := c.Get(ctx, key)
	if err != nil {
		return fmt.Errorf("reading: %w", err)
	}
	got, err := io.ReadAll(io.LimitReader(rc, 1<<10))
	rc.Close()
	if err != nil || !bytes.Equal(got, payload) {
		return errors.New("reading: the test object came back different")
	}
	if err := c.Delete(ctx, key); err != nil {
		return fmt.Errorf("deleting: %w", err)
	}
	return nil
}
