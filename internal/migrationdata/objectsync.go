package migrationdata

import (
	"context"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"

	"pantau/internal/s3"
)

// ObjectSpec selects the objects to copy from a GCS bucket and prefix into an S3 bucket and prefix.
type ObjectSpec struct {
	SourceBucket string
	SourcePrefix string
	TargetBucket string // the S3 bucket is fixed by the target account; this name must match its configuration
	TargetPrefix string
}

// Validate checks every name that reaches a URL.
func (o ObjectSpec) Validate() error {
	if err := ValidBucket(o.SourceBucket); err != nil {
		return fmt.Errorf("source: %w", err)
	}
	if err := ValidBucket(o.TargetBucket); err != nil {
		return fmt.Errorf("target: %w", err)
	}
	if err := ValidPrefix(o.SourcePrefix); err != nil {
		return fmt.Errorf("source: %w", err)
	}
	return ValidPrefix(o.TargetPrefix)
}

// GCSObject is one object of a GCS bucket.
type GCSObject struct {
	Name string
	Size int64
	MD5  string // lowercase hex
}

// ObjectSource lists and reads GCS objects.
type ObjectSource interface {
	List(ctx context.Context, bucket, prefix string) ([]GCSObject, error)
	Get(ctx context.Context, bucket, name string) (io.ReadCloser, error)
}

// ObjectTarget lists, reads back and writes S3 objects. *s3.Client satisfies it.
type ObjectTarget interface {
	List(ctx context.Context, prefix string) ([]s3.ObjectInfo, error)
	Head(ctx context.Context, key string) (s3.ObjectInfo, bool, error)
	Upload(ctx context.Context, key string, r io.Reader, size int64) error
}

// ObjectPlan is what a sync would do. Dry runs return it without writing anything.
type ObjectPlan struct {
	Total    int      `json:"total"`
	New      []string `json:"new"`     // missing on the target
	Changed  []string `json:"changed"` // present with a different size or content hash
	Same     int      `json:"same"`
	NewBytes int64    `json:"new_bytes"`
}

// ObjectResult is the outcome of a sync: what was copied and how many copies verified.
type ObjectResult struct {
	Copied   int      `json:"copied"`
	Verified int      `json:"verified"`
	Failed   []string `json:"failed"`
	Bytes    int64    `json:"bytes"`
}

// targetKey maps a source object name to its key under the target prefix.
func (o ObjectSpec) targetKey(name string) string {
	return o.TargetPrefix + strings.TrimPrefix(name, o.SourcePrefix)
}

// Plan lists both sides and classifies every source object. It never writes.
func Plan(ctx context.Context, src ObjectSource, dst ObjectTarget, o ObjectSpec) (ObjectPlan, error) {
	if err := o.Validate(); err != nil {
		return ObjectPlan{}, err
	}
	objs, existing, err := listBoth(ctx, src, dst, o)
	if err != nil {
		return ObjectPlan{}, err
	}
	return classify(objs, existing, o), nil
}

// listBoth reads the source and the target listings once each.
func listBoth(ctx context.Context, src ObjectSource, dst ObjectTarget, o ObjectSpec) ([]GCSObject, []s3.ObjectInfo, error) {
	objs, err := src.List(ctx, o.SourceBucket, o.SourcePrefix)
	if err != nil {
		return nil, nil, fmt.Errorf("list source: %w", err)
	}
	existing, err := dst.List(ctx, o.TargetPrefix)
	if err != nil {
		return nil, nil, fmt.Errorf("list target: %w", err)
	}
	return objs, existing, nil
}

// classify sorts every source object into new, changed or same, from the two listings.
func classify(objs []GCSObject, existing []s3.ObjectInfo, o ObjectSpec) ObjectPlan {
	have := make(map[string]s3.ObjectInfo, len(existing))
	for _, e := range existing {
		have[e.Key] = e
	}
	plan := ObjectPlan{Total: len(objs), New: []string{}, Changed: []string{}}
	for _, obj := range objs {
		key := o.targetKey(obj.Name)
		cur, ok := have[key]
		switch {
		case !ok:
			plan.New = append(plan.New, obj.Name)
			plan.NewBytes += obj.Size
		case differs(obj, cur):
			plan.Changed = append(plan.Changed, obj.Name)
		default:
			plan.Same++
		}
	}
	sort.Strings(plan.New)
	sort.Strings(plan.Changed)
	return plan
}

// differs compares size, and the content hash when S3 holds a single-part object (its ETag is then the MD5). Multipart
// ETags carry a "-N" suffix and cannot be compared with an MD5, so for those only the size decides.
func differs(src GCSObject, cur s3.ObjectInfo) bool {
	if cur.Size != src.Size {
		return true
	}
	if strings.Contains(cur.ETag, "-") || src.MD5 == "" {
		return false
	}
	return !strings.EqualFold(cur.ETag, src.MD5)
}

// Sync copies every new or changed object. It runs up to workers copies at once, each one a GCS GET piped straight into
// an S3 PUT, and it reads each copy back to verify it. One failed object does not stop the others; failures are listed.
func Sync(ctx context.Context, src ObjectSource, dst ObjectTarget, o ObjectSpec, workers int, progress func(bytes int64)) (ObjectResult, error) {
	if workers < 1 {
		workers = 1
	}
	if err := o.Validate(); err != nil {
		return ObjectResult{}, err
	}
	objs, existing, err := listBoth(ctx, src, dst, o)
	if err != nil {
		return ObjectResult{}, err
	}
	plan := classify(objs, existing, o)
	byName := make(map[string]GCSObject, len(objs))
	for _, obj := range objs {
		byName[obj.Name] = obj
	}
	todo := append(append([]string{}, plan.New...), plan.Changed...)

	jobs := make(chan GCSObject)
	var (
		mu    sync.Mutex
		res   = ObjectResult{Failed: []string{}}
		moved atomic.Int64
		wg    sync.WaitGroup
	)
	report := func(ok bool, name string, n int64, err error) {
		mu.Lock()
		defer mu.Unlock()
		if !ok {
			res.Failed = append(res.Failed, name+": "+err.Error())
			return
		}
		res.Copied++
		res.Verified++
		res.Bytes += n
	}
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for obj := range jobs {
				if err := copyObject(ctx, src, dst, o, obj, &moved, progress); err != nil {
					report(false, obj.Name, 0, err)
					continue
				}
				report(true, obj.Name, obj.Size, nil)
			}
		}()
	}
feed:
	for _, name := range todo {
		obj, ok := byName[name]
		if !ok {
			report(false, name, 0, errors.New("disappeared from the source listing"))
			continue
		}
		select {
		case jobs <- obj:
		case <-ctx.Done():
			break feed
		}
	}
	close(jobs)
	wg.Wait()
	sort.Strings(res.Failed)
	if err := ctx.Err(); err != nil {
		return res, err
	}
	return res, nil
}

// copyObject streams one object and verifies the target: same size, and for single-part objects the same MD5.
func copyObject(ctx context.Context, src ObjectSource, dst ObjectTarget, o ObjectSpec, obj GCSObject, moved *atomic.Int64, progress func(int64)) error {
	rc, err := src.Get(ctx, o.SourceBucket, obj.Name)
	if err != nil {
		return fmt.Errorf("read: %w", err)
	}
	counted := &countingReader{r: rc, onRead: func(n int) {
		total := moved.Add(int64(n))
		if progress != nil {
			progress(total)
		}
	}}
	key := o.targetKey(obj.Name)
	err = dst.Upload(ctx, key, counted, obj.Size)
	rc.Close()
	if err != nil {
		return fmt.Errorf("write: %w", err)
	}
	info, ok, err := dst.Head(ctx, key)
	if err != nil {
		return fmt.Errorf("verify: %w", err)
	}
	if !ok || info.Size != obj.Size {
		return fmt.Errorf("verify: size %d on the target, %d on the source", info.Size, obj.Size)
	}
	if obj.Size < s3.SinglePartMaxBytes && obj.MD5 != "" && !strings.EqualFold(info.ETag, obj.MD5) {
		return errors.New("verify: content hash differs from the source")
	}
	return nil
}

type countingReader struct {
	r      io.Reader
	onRead func(n int)
}

func (c *countingReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	if n > 0 && c.onRead != nil {
		c.onRead(n)
	}
	return n, err
}

// ---- GCS over the JSON API, with a bearer token from a service account

// GCSClient talks to the Google Cloud Storage JSON API.
type GCSClient struct {
	HTTP  *http.Client
	Base  string // default https://storage.googleapis.com
	Token string
}

func (g GCSClient) base() string {
	if g.Base == "" {
		return "https://storage.googleapis.com"
	}
	return strings.TrimRight(g.Base, "/")
}

func (g GCSClient) get(ctx context.Context, u string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+g.Token)
	resp, err := g.HTTP.Do(req)
	if err != nil {
		return nil, errors.New("request to GCS failed")
	}
	if resp.StatusCode != http.StatusOK {
		var e struct {
			Error struct {
				Status string `json:"status"`
			} `json:"error"`
		}
		_ = json.NewDecoder(io.LimitReader(resp.Body, 4<<10)).Decode(&e)
		resp.Body.Close()
		return nil, fmt.Errorf("GCS HTTP %d %s", resp.StatusCode, e.Error.Status)
	}
	return resp, nil
}

// List returns every object under prefix, following page tokens.
func (g GCSClient) List(ctx context.Context, bucket, prefix string) ([]GCSObject, error) {
	var out []GCSObject
	token := ""
	for page := 0; page < 10000; page++ {
		q := url.Values{"prefix": {prefix}, "fields": {"items(name,size,md5Hash),nextPageToken"}}
		if token != "" {
			q.Set("pageToken", token)
		}
		resp, err := g.get(ctx, g.base()+"/storage/v1/b/"+url.PathEscape(bucket)+"/o?"+q.Encode())
		if err != nil {
			return nil, err
		}
		var r struct {
			Items []struct {
				Name    string `json:"name"`
				Size    string `json:"size"`
				MD5Hash string `json:"md5Hash"`
			} `json:"items"`
			NextPageToken string `json:"nextPageToken"`
		}
		err = json.NewDecoder(resp.Body).Decode(&r)
		resp.Body.Close()
		if err != nil {
			return nil, errors.New("GCS returned an unreadable object list")
		}
		for _, it := range r.Items {
			size, _ := strconv.ParseInt(it.Size, 10, 64)
			out = append(out, GCSObject{Name: it.Name, Size: size, MD5: md5Hex(it.MD5Hash)})
		}
		if r.NextPageToken == "" {
			return out, nil
		}
		token = r.NextPageToken
	}
	return nil, errors.New("GCS listing has too many pages")
}

// Get opens the object body for streaming.
func (g GCSClient) Get(ctx context.Context, bucket, name string) (io.ReadCloser, error) {
	resp, err := g.get(ctx, g.base()+"/storage/v1/b/"+url.PathEscape(bucket)+"/o/"+url.PathEscape(name)+"?alt=media")
	if err != nil {
		return nil, err
	}
	return resp.Body, nil
}

// md5Hex converts GCS's base64 MD5 to the hex form S3 uses in its ETag.
func md5Hex(b64 string) string {
	raw, err := base64.StdEncoding.DecodeString(b64)
	if err != nil {
		return ""
	}
	return hex.EncodeToString(raw)
}
