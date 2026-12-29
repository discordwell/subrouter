package transcript

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"
)

const (
	gceMetadataTokenURL    = "http://metadata.google.internal/computeMetadata/v1/instance/service-accounts/default/token"
	gcsUploadBaseURL       = "https://storage.googleapis.com/upload/storage/v1"
	gcsStorageBaseURL      = "https://storage.googleapis.com/storage/v1"
	gcsTokenRefreshPadding = time.Minute
)

// gcsBucket is a bucket at Google. It signs in as the machine that it runs on, through Google's metadata server, so it works on
// Google's own machines alone.
type gcsBucket struct {
	bucket, prefix string
	client         *http.Client
	token          string
	tokenExpiry    time.Time
}

// NewGCSBucket is the bucket, with an optional prefix, of a gs:// address.
func NewGCSBucket(destination string) (Cloud, error) {
	address, ok := strings.CutPrefix(strings.TrimSpace(destination), "gs://")
	bucket, prefix, _ := strings.Cut(address, "/")
	if !ok || bucket == "" {
		return nil, fmt.Errorf("%q is no gs://bucket/prefix", destination)
	}
	return &gcsBucket{bucket: bucket, prefix: strings.Trim(prefix, "/"), client: &http.Client{}}, nil
}

func (g *gcsBucket) Destination() string {
	return "gs://" + strings.TrimSuffix(g.bucket+"/"+g.prefix, "/")
}

func (g *gcsBucket) object(name string) string {
	if g.prefix != "" {
		name = g.prefix + "/" + name
	}
	return name
}

func (g *gcsBucket) objectURL(object string) string {
	return gcsStorageBaseURL + "/b/" + url.PathEscape(g.bucket) + "/o/" + url.PathEscape(object)
}

func (g *gcsBucket) size(ctx context.Context, name string) (int64, error) {
	var object struct {
		Size int64 `json:"size,string"`
	}
	found, err := g.askJSON(ctx, g.objectURL(g.object(name))+"?fields=size", &object)
	if err != nil || !found {
		return 0, err
	}
	return object.Size, nil
}

func (g *gcsBucket) start(ctx context.Context, name string, n int64) ([]byte, error) {
	response, err := g.send(ctx, http.MethodGet, g.objectURL(g.object(name))+"?alt=media", nil, 0, map[string]string{"Range": fmt.Sprintf("bytes=0-%d", n-1)})
	if err != nil {
		return nil, err
	}
	defer response.Body.Close()
	return io.ReadAll(io.LimitReader(response.Body, n))
}

// extend sends the whole file, since an object here takes no more bytes. The old one stands until the new one is complete.
func (g *gcsBucket) extend(ctx context.Context, name string, file *os.File, _, size int64) error {
	begun, err := g.send(ctx, http.MethodPost, gcsUploadBaseURL+"/b/"+url.PathEscape(g.bucket)+"/o?uploadType=resumable&name="+url.QueryEscape(g.object(name)), nil, 0, map[string]string{
		"X-Upload-Content-Type": "application/octet-stream", "X-Upload-Content-Length": strconv.FormatInt(size, 10),
	})
	if err != nil {
		return err
	}
	_ = begun.Body.Close()
	at := begun.Header.Get("Location")
	if at == "" {
		return fmt.Errorf("gcs resumable upload did not return a Location header")
	}
	sent, err := g.send(ctx, http.MethodPut, at, io.LimitReader(file, size), size, map[string]string{"Content-Type": "application/octet-stream"})
	if err != nil {
		return err
	}
	return sent.Body.Close()
}

func (g *gcsBucket) forget(ctx context.Context, prefix string) error {
	for {
		var list struct {
			Items []struct {
				Name string `json:"name"`
			} `json:"items"`
		}
		if _, err := g.askJSON(ctx, gcsStorageBaseURL+"/b/"+url.PathEscape(g.bucket)+"/o?fields=items(name)&prefix="+url.QueryEscape(g.object(prefix)), &list); err != nil {
			return err
		}
		if len(list.Items) == 0 {
			return nil
		}
		for _, item := range list.Items {
			response, err := g.send(ctx, http.MethodDelete, g.objectURL(item.Name), nil, 0, nil)
			if err != nil && !isGCSStatus(err, http.StatusNotFound) {
				return err
			}
			if err == nil {
				_ = response.Body.Close()
			}
		}
	}
}

func (g *gcsBucket) askJSON(ctx context.Context, address string, answer any) (found bool, err error) {
	response, err := g.send(ctx, http.MethodGet, address, nil, 0, nil)
	if isGCSStatus(err, http.StatusNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	defer response.Body.Close()
	return true, json.NewDecoder(response.Body).Decode(answer)
}

type gcsError struct {
	status  int
	message string
}

func (e gcsError) Error() string { return e.message }

func isGCSStatus(err error, status int) bool {
	refused, ok := err.(gcsError)
	return ok && refused.status == status
}

// send returns the answer to a request, or an error for one that says no.
func (g *gcsBucket) send(ctx context.Context, method, address string, body io.Reader, size int64, headers map[string]string) (*http.Response, error) {
	request, err := http.NewRequestWithContext(ctx, method, address, body)
	if err != nil {
		return nil, err
	}
	request.ContentLength = size
	for name, value := range headers {
		request.Header.Set(name, value)
	}
	if address != gceMetadataTokenURL {
		token, err := g.bearerToken(ctx)
		if err != nil {
			return nil, fmt.Errorf("sign in to Google Cloud Storage, which works on Google's own machines alone: %w", err)
		}
		request.Header.Set("Authorization", "Bearer "+token)
	}
	response, err := g.client.Do(request)
	if err != nil {
		return nil, err
	}
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		defer response.Body.Close()
		said, _ := io.ReadAll(io.LimitReader(response.Body, 4096))
		return nil, gcsError{response.StatusCode, fmt.Sprintf("gcs %s: %s", response.Status, strings.TrimSpace(string(said)))}
	}
	return response, nil
}

func (g *gcsBucket) bearerToken(ctx context.Context) (string, error) {
	if g.token != "" && time.Until(g.tokenExpiry) > gcsTokenRefreshPadding {
		return g.token, nil
	}
	response, err := g.send(ctx, http.MethodGet, gceMetadataTokenURL, nil, 0, map[string]string{"Metadata-Flavor": "Google"})
	if err != nil {
		return "", err
	}
	defer response.Body.Close()
	var answer struct {
		AccessToken string `json:"access_token"`
		ExpiresIn   int64  `json:"expires_in"`
	}
	if err := json.NewDecoder(response.Body).Decode(&answer); err != nil {
		return "", err
	}
	if answer.AccessToken == "" {
		return "", fmt.Errorf("metadata token response did not include an access token")
	}
	g.token, g.tokenExpiry = answer.AccessToken, time.Now().Add(time.Duration(answer.ExpiresIn)*time.Second)
	return g.token, nil
}
