package s3

import (
	"context"
	"encoding/xml"
	"errors"
	"net/http"
	"net/url"
	"strconv"
	"strings"
)

// SinglePartMaxBytes is the largest object Upload sends in one PUT. For those objects the ETag is the MD5 of the content.
const SinglePartMaxBytes = minPartSize

// ObjectInfo is one object as S3 lists or reports it. ETag has no quotes.
type ObjectInfo struct {
	Key  string
	Size int64
	ETag string
}

// List returns every object under prefix, following continuation tokens.
func (c *Client) List(ctx context.Context, prefix string) ([]ObjectInfo, error) {
	var out []ObjectInfo
	token := ""
	for page := 0; page < 10000; page++ {
		q := url.Values{"list-type": {"2"}, "prefix": {prefix}}
		if token != "" {
			q.Set("continuation-token", token)
		}
		resp, err := c.do(ctx, http.MethodGet, "", q, nil)
		if err != nil {
			return nil, err
		}
		var r struct {
			IsTruncated bool   `xml:"IsTruncated"`
			NextToken   string `xml:"NextContinuationToken"`
			Contents    []struct {
				Key  string `xml:"Key"`
				Size int64  `xml:"Size"`
				ETag string `xml:"ETag"`
			} `xml:"Contents"`
		}
		err = xml.NewDecoder(resp.Body).Decode(&r)
		resp.Body.Close()
		if err != nil {
			return nil, errors.New("S3 returned an unreadable object list")
		}
		for _, o := range r.Contents {
			out = append(out, ObjectInfo{Key: o.Key, Size: o.Size, ETag: strings.Trim(o.ETag, `"`)})
		}
		if !r.IsTruncated || r.NextToken == "" {
			return out, nil
		}
		token = r.NextToken
	}
	return nil, errors.New("S3 listing has too many pages")
}

// Head reports whether key exists and, if so, its size and ETag. A missing key is not an error.
func (c *Client) Head(ctx context.Context, key string) (ObjectInfo, bool, error) {
	resp, err := c.do(ctx, http.MethodHead, key, nil, nil)
	if err != nil {
		var se *Error
		if errors.As(err, &se) && se.Status == http.StatusNotFound {
			return ObjectInfo{}, false, nil
		}
		return ObjectInfo{}, false, err
	}
	defer resp.Body.Close()
	size, _ := strconv.ParseInt(resp.Header.Get("Content-Length"), 10, 64)
	return ObjectInfo{Key: key, Size: size, ETag: strings.Trim(resp.Header.Get("ETag"), `"`)}, true, nil
}
