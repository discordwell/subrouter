package transcript

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/md5"
	"crypto/sha256"
	"encoding/base64"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"os"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	azureBlobAPIVersion = "2021-08-06"
	// azureAppendBlockMaxBytes is the service limit for one append.
	azureAppendBlockMaxBytes = 4 << 20
	// azureBlobRetryAttempts bounds how many times one request is sent when the service is busy. It answers a busy account
	// with 503, and a copier that gives up on the first one falls behind for good.
	azureBlobRetryAttempts = 4
	// defaultAzureBytesPerSecond paces uploads at 2 MiB/s. The first backlog once took a server's whole uplink for hours, and
	// the turns share that line.
	defaultAzureBytesPerSecond = 2 << 20
)

// AzureBlobClientConfig names a container (https://account.blob.core.windows.net/container, with an optional prefix path) and its
// credential.
type AzureBlobClientConfig struct {
	Destination string
	// AccountKey is the storage account's shared key. It does not run out, as a SAS does.
	AccountKey string
	// SASToken is used when there is no account key.
	SASToken string
	// MaxBytesPerSecond caps uploads. Zero is the default, below zero no cap.
	MaxBytesPerSecond int64
	Client            *http.Client
	// Backoff is the wait before a request is sent again. Nil is 1, 2, 4 and 8 seconds.
	Backoff func(attempt int) time.Duration
}

// AzureBlobClient writes, lists and reads the blobs of a container, by the REST API alone.
type AzureBlobClient struct {
	account, container, prefix, endpoint string
	accountKey                           []byte
	sasQuery                             string
	client                               *http.Client
	backoff                              func(attempt int) time.Duration
	pace                                 *uploadPacer
}

// NewAzureBlobClient returns a client, or why the address or the credential is unusable.
func NewAzureBlobClient(config AzureBlobClientConfig) (*AzureBlobClient, error) {
	destination := strings.TrimSpace(config.Destination)
	at, err := url.Parse(destination)
	if err != nil {
		return nil, err
	}
	container, prefix, _ := strings.Cut(strings.Trim(at.Path, "/"), "/")
	if at.Scheme != "https" && at.Scheme != "http" || at.Host == "" || container == "" {
		return nil, fmt.Errorf("azure blob destination %q is no https://<account>.blob.core.windows.net/<container>", destination)
	}
	c := &AzureBlobClient{
		container: container, prefix: prefix, endpoint: at.Scheme + "://" + at.Host,
		sasQuery: strings.TrimPrefix(strings.TrimSpace(config.SASToken), "?"),
		client:   config.Client, backoff: config.Backoff, pace: newUploadPacer(config.MaxBytesPerSecond, nil, nil),
	}
	c.account, _, _ = strings.Cut(at.Host, ".")
	key := strings.TrimSpace(config.AccountKey)
	if key == "" && c.sasQuery == "" {
		return nil, fmt.Errorf("azure blob destination %q has no account key or SAS token", destination)
	}
	if c.accountKey, err = base64.StdEncoding.DecodeString(key); err != nil {
		return nil, errors.New("azure account key is not base64")
	}
	if c.client == nil {
		c.client = &http.Client{}
	}
	if c.backoff == nil {
		c.backoff = func(attempt int) time.Duration { return min(time.Second<<attempt, 8*time.Second) }
	}
	return c, nil
}

// Destination is the address of the container with the prefix.
func (c *AzureBlobClient) Destination() string {
	return strings.TrimSuffix(c.endpoint+"/"+c.container+"/"+c.prefix, "/")
}

// Prefix is the client's own path prefix inside the container.
func (c *AzureBlobClient) Prefix() string { return c.prefix }

func (c *AzureBlobClient) blobName(name string) string {
	return strings.TrimPrefix(c.prefix+"/"+strings.TrimLeft(name, "/"), "/")
}

// The calls of a Copier. A plain file is an append blob, so that each byte goes up once: a busy chat's file reaches gigabytes, and
// Azure answered sending it whole each time with "503 The server is busy".

func (c *AzureBlobClient) size(ctx context.Context, name string) (int64, error) {
	response, err := c.send(ctx, azureRequest{method: http.MethodHead, blob: c.blobName(name)})
	if isAzureStatus(err, http.StatusNotFound) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	_ = response.Body.Close()
	if !strings.EqualFold(response.Header.Get("x-ms-blob-type"), "AppendBlob") {
		return -1, nil
	}
	return strconv.ParseInt(response.Header.Get("Content-Length"), 10, 64)
}

func (c *AzureBlobClient) start(ctx context.Context, name string, n int64) ([]byte, error) {
	return c.ReadRange(ctx, name, 0, n)
}

// extend appends block by block. Each says at which length of the blob it belongs, so that one which is sent twice lands once.
func (c *AzureBlobClient) extend(ctx context.Context, name string, file *os.File, have, size int64) error {
	blob := c.blobName(name)
	if have == 0 {
		if err := c.do(ctx, azureRequest{method: http.MethodPut, blob: blob, headers: map[string]string{
			"x-ms-blob-type": "AppendBlob", "Content-Type": "application/x-ndjson",
		}}); err != nil {
			return err
		}
	}
	for at := have; at < size; {
		block := make([]byte, min(size-at, azureAppendBlockMaxBytes))
		if _, err := file.ReadAt(block, at); err != nil {
			return err
		}
		err := c.do(ctx, azureRequest{method: http.MethodPut, blob: blob, query: "comp=appendblock", body: block, headers: map[string]string{
			"x-ms-blob-condition-appendpos": strconv.FormatInt(at, 10), "Content-Type": "application/x-ndjson",
		}})
		at += int64(len(block))
		if isAzureStatus(err, http.StatusPreconditionFailed) { // an earlier try of it landed, if the blob is as long as after it
			if now, sizeErr := c.size(ctx, name); sizeErr == nil && now == at {
				err = nil
			}
		}
		if err != nil {
			return err
		}
	}
	return nil
}

func (c *AzureBlobClient) forget(ctx context.Context, prefix string) error {
	var names []string
	if err := c.ListBlobs(ctx, c.blobName(prefix), func(blob AzureBlobEntry) error {
		names = append(names, blob.Name)
		return nil
	}); err != nil {
		return err
	}
	for _, name := range names {
		err := c.do(ctx, azureRequest{method: http.MethodDelete, blob: name, headers: map[string]string{"x-ms-delete-snapshots": "include"}})
		if err != nil && !isAzureStatus(err, http.StatusNotFound) {
			return err
		}
	}
	return nil
}

// The calls of a segment writer. A credential that may create and write is enough for them.

// PutBlock stages one block. The service checks the block against its
// Content-MD5, so a block that arrives damaged is refused, not stored.
func (c *AzureBlobClient) PutBlock(ctx context.Context, blob, blockID string, data []byte) error {
	return c.put(ctx, blob, "comp=block&blockid="+url.QueryEscape(blockID), map[string]string{
		"Content-MD5":  contentMD5(data),
		"Content-Type": "application/octet-stream",
	}, data)
}

// PutBlockList commits staged blocks, in order, as the blob's content.
func (c *AzureBlobClient) PutBlockList(ctx context.Context, blob string, blockIDs []string, contentType string, metadata map[string]string) error {
	var list bytes.Buffer
	list.WriteString(`<?xml version="1.0" encoding="utf-8"?><BlockList>`)
	for _, id := range blockIDs {
		list.WriteString("<Latest>")
		_ = xml.EscapeText(&list, []byte(id))
		list.WriteString("</Latest>")
	}
	list.WriteString("</BlockList>")
	headers := map[string]string{
		"Content-Type":           "application/xml",
		"Content-MD5":            contentMD5(list.Bytes()),
		"x-ms-blob-content-type": contentType,
	}
	for key, value := range metadata {
		headers["x-ms-meta-"+key] = safeMetaValue(value)
	}
	return c.put(ctx, blob, "comp=blocklist", headers, list.Bytes())
}

// PutBlob writes a whole small blob in one request.
func (c *AzureBlobClient) PutBlob(ctx context.Context, blob string, data []byte, contentType string) error {
	return c.put(ctx, blob, "", map[string]string{
		"x-ms-blob-type": "BlockBlob",
		"Content-Type":   contentType,
		"Content-MD5":    contentMD5(data),
	}, data)
}

// put says which errors no second try can mend: a refused credential or a malformed request.
func (c *AzureBlobClient) put(ctx context.Context, blob, query string, headers map[string]string, data []byte) error {
	err := c.do(ctx, azureRequest{method: http.MethodPut, blob: c.blobName(blob), query: query, headers: headers, body: data})
	if refused, ok := err.(azureBlobError); ok && !azureBlobRetryableStatus(refused.status) {
		return PermanentError{Err: err}
	}
	return err
}

func contentMD5(data []byte) string {
	sum := md5.Sum(data)
	return base64.StdEncoding.EncodeToString(sum[:])
}

// safeMetaValue keeps metadata values to the ASCII Azure accepts.
func safeMetaValue(value string) string {
	return strings.Map(func(r rune) rune {
		if r < 0x20 || r >= 0x7f {
			return -1
		}
		return r
	}, value)
}

// The calls of whoever reads.

// ReadRange reads [offset, offset+length) of a blob named relative to the
// client's prefix, as index rows name them.
func (c *AzureBlobClient) ReadRange(ctx context.Context, name string, offset, length int64) ([]byte, error) {
	response, err := c.send(ctx, azureRequest{method: http.MethodGet, blob: c.blobName(name), headers: map[string]string{
		"x-ms-range": fmt.Sprintf("bytes=%d-%d", offset, offset+length-1),
	}})
	if err != nil {
		return nil, err
	}
	defer response.Body.Close()
	return io.ReadAll(response.Body)
}

// OpenBlob streams a blob by its container-relative name.
func (c *AzureBlobClient) OpenBlob(ctx context.Context, name string) (io.ReadCloser, int64, error) {
	response, err := c.send(ctx, azureRequest{method: http.MethodGet, blob: name})
	if err != nil {
		return nil, 0, err
	}
	return response.Body, response.ContentLength, nil
}

// AzureBlobEntry is one listed blob.
type AzureBlobEntry struct {
	Name     string
	Size     int64
	BlobType string
}

// ListBlobs lists blob names under prefix, relative to the container (not to
// the client's own prefix), following continuation markers.
func (c *AzureBlobClient) ListBlobs(ctx context.Context, prefix string, visit func(AzureBlobEntry) error) error {
	marker := ""
	for {
		query := "restype=container&comp=list&maxresults=5000&prefix=" + url.QueryEscape(prefix)
		if marker != "" {
			query += "&marker=" + url.QueryEscape(marker)
		}
		response, err := c.send(ctx, azureRequest{method: http.MethodGet, query: query})
		if err != nil {
			return err
		}
		body, err := io.ReadAll(response.Body)
		_ = response.Body.Close()
		if err != nil {
			return err
		}
		var result struct {
			Blobs []struct {
				Name       string `xml:"Name"`
				Properties struct {
					ContentLength int64  `xml:"Content-Length"`
					BlobType      string `xml:"BlobType"`
				} `xml:"Properties"`
			} `xml:"Blobs>Blob"`
			NextMarker string `xml:"NextMarker"`
		}
		if err := xml.Unmarshal(bytes.TrimPrefix(body, []byte("\xef\xbb\xbf")), &result); err != nil {
			return err
		}
		for _, blob := range result.Blobs {
			if err := visit(AzureBlobEntry{Name: blob.Name, Size: blob.Properties.ContentLength, BlobType: blob.Properties.BlobType}); err != nil {
				return err
			}
		}
		if marker = result.NextMarker; marker == "" {
			return nil
		}
	}
}

// azureRequest is one call. blob is the name in the container, "" for the container itself.
type azureRequest struct {
	method, blob, query string
	headers             map[string]string
	body                []byte
}

type azureBlobError struct {
	status  int
	message string
}

func (e azureBlobError) Error() string { return e.message }

func isAzureStatus(err error, status int) bool {
	refused, ok := err.(azureBlobError)
	return ok && refused.status == status
}

// do is send for a call whose answer says nothing.
func (c *AzureBlobClient) do(ctx context.Context, r azureRequest) error {
	response, err := c.send(ctx, r)
	if err != nil {
		return err
	}
	return response.Body.Close()
}

// send returns the answer to a request, or an error for one that says no. While the service is busy it sends the request again,
// signed anew, since the signature holds the time.
func (c *AzureBlobClient) send(ctx context.Context, r azureRequest) (*http.Response, error) {
	if err := c.pace.reserve(ctx, int64(len(r.body))); err != nil {
		return nil, err
	}
	var last error
	for attempt := range azureBlobRetryAttempts {
		request, err := c.signed(ctx, r)
		if err != nil {
			return nil, err
		}
		response, err := c.client.Do(request)
		if err == nil && response.StatusCode >= 200 && response.StatusCode < 300 {
			return response, nil
		}
		if at := (*url.Error)(nil); errors.As(err, &at) {
			err = at.Err // without the address, which holds the SAS
		}
		if last = err; err == nil {
			said, _ := io.ReadAll(io.LimitReader(response.Body, 4096))
			_ = response.Body.Close()
			last = azureBlobError{response.StatusCode, fmt.Sprintf("azure blob %s: %s", response.Status, strings.TrimSpace(string(said)))}
			if !azureBlobRetryableStatus(response.StatusCode) {
				return nil, last
			}
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(c.backoff(attempt)):
		}
	}
	return nil, last
}

// azureBlobRetryableStatus reports whether the service asked us to come back
// later rather than refusing the request itself.
func azureBlobRetryableStatus(status int) bool {
	return status == http.StatusTooManyRequests || status == http.StatusRequestTimeout || status >= 500
}

func (c *AzureBlobClient) signed(ctx context.Context, r azureRequest) (*http.Request, error) {
	segments := strings.Split(c.container+"/"+r.blob, "/")
	for i, segment := range segments {
		segments[i] = url.PathEscape(segment)
	}
	query := r.query
	if len(c.accountKey) == 0 {
		query = strings.Trim(query+"&"+c.sasQuery, "&")
	}
	target := strings.TrimSuffix(c.endpoint+"/"+strings.Join(segments, "/"), "/")
	if query != "" {
		target += "?" + query
	}
	request, err := http.NewRequestWithContext(ctx, r.method, target, bytes.NewReader(r.body))
	if err != nil {
		return nil, err
	}
	for name, value := range r.headers {
		request.Header.Set(name, value)
	}
	if len(c.accountKey) == 0 {
		return request, nil
	}
	request.Header.Set("x-ms-date", time.Now().UTC().Format(http.TimeFormat))
	request.Header.Set("x-ms-version", azureBlobAPIVersion)
	request.Header.Set("Authorization", "SharedKey "+c.account+":"+c.signature(request))
	return request, nil
}

// signature is Azure's Shared Key: the fixed headers, then each x-ms-* header, then the resource with its query. Azure answers 403,
// and does not say which header, when one that goes with the request is not in it.
func (c *AzureBlobClient) signature(request *http.Request) string {
	length := "" // and not 0
	if request.ContentLength > 0 {
		length = strconv.FormatInt(request.ContentLength, 10)
	}
	lines := []string{
		request.Method, "", "", length, request.Header.Get("Content-MD5"), request.Header.Get("Content-Type"),
		"", "", "", "", "", "", // Date, which x-ms-date stands for, four conditions and Range
	}
	var own []string
	for name := range request.Header {
		if name := strings.ToLower(name); strings.HasPrefix(name, "x-ms-") {
			own = append(own, name)
		}
	}
	sort.Strings(own)
	for _, name := range own {
		lines = append(lines, name+":"+strings.TrimSpace(request.Header.Get(name)))
	}
	lines = append(lines, "/"+c.account+request.URL.EscapedPath())
	query := request.URL.Query()
	for _, name := range slices.Sorted(maps.Keys(query)) {
		sort.Strings(query[name])
		lines = append(lines, strings.ToLower(name)+":"+strings.Join(query[name], ","))
	}
	mac := hmac.New(sha256.New, c.accountKey)
	_, _ = mac.Write([]byte(strings.Join(lines, "\n")))
	return base64.StdEncoding.EncodeToString(mac.Sum(nil))
}

// uploadPacer spreads upload bytes over time. It is deliberately simple: the
// goal is to leave the link usable, not to hit a precise rate.
type uploadPacer struct {
	mu           sync.Mutex
	bytesPerSec  int64
	nextFreeTime time.Time
	sleep        func(context.Context, time.Duration) error
	now          func() time.Time
}

func newUploadPacer(bytesPerSecond int64, sleep func(context.Context, time.Duration) error, now func() time.Time) *uploadPacer {
	if bytesPerSecond == 0 {
		bytesPerSecond = defaultAzureBytesPerSecond
	}
	if bytesPerSecond < 0 {
		return nil
	}
	if sleep == nil {
		sleep = func(ctx context.Context, wait time.Duration) error {
			timer := time.NewTimer(wait)
			defer timer.Stop()
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-timer.C:
				return nil
			}
		}
	}
	if now == nil {
		now = time.Now
	}
	return &uploadPacer{bytesPerSec: bytesPerSecond, sleep: sleep, now: now}
}

// reserve waits until sending this many bytes stays inside the cap.
func (p *uploadPacer) reserve(ctx context.Context, bytes int64) error {
	if p == nil || bytes <= 0 {
		return nil
	}
	p.mu.Lock()
	now := p.now()
	if p.nextFreeTime.Before(now) {
		p.nextFreeTime = now
	}
	wait := p.nextFreeTime.Sub(now)
	p.nextFreeTime = p.nextFreeTime.Add(time.Duration(float64(bytes) / float64(p.bytesPerSec) * float64(time.Second)))
	p.mu.Unlock()
	if wait <= 0 {
		return nil
	}
	return p.sleep(ctx, wait)
}
