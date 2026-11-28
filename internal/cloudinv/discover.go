// Package cloudinv lists the virtual machines of a cloud account. It is read-only: it issues list calls only
// (GCP aggregated instances, EC2 DescribeInstances) and never creates, changes or deletes a resource.
package cloudinv

import (
	"context"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strings"
	"time"

	"pantau/internal/terraform"
)

// Instance is one virtual machine as its cloud provider lists it. It never carries credentials.
type Instance struct {
	Provider   string            `json:"provider"`
	InstanceID string            `json:"instance_id"`
	Name       string            `json:"name"`
	Region     string            `json:"region"`
	Zone       string            `json:"zone"`
	Type       string            `json:"instance_type"`
	State      string            `json:"state"`
	PrivateIP  string            `json:"private_ip"`
	PublicIP   string            `json:"public_ip"`
	Labels     map[string]string `json:"labels"`
}

// ErrUnsupported is returned for providers without a discovery driver.
var ErrUnsupported = errors.New("VM discovery is available for gcp and aws accounts only")

// awsRegionRe matches AWS region names such as us-east-1, ap-southeast-3 and us-gov-west-1.
var awsRegionRe = regexp.MustCompile(`^[a-z]{2}(-[a-z]+)+-[0-9]+$`)

// maxPages bounds pagination so a misbehaving endpoint cannot loop forever.
const maxPages = 50

// Client lists VMs. The URL fields are overridden by tests to point at httptest servers.
type Client struct {
	HTTP       *http.Client
	GCPCompute string // %s is the GCP project ID
	GCPToken   string
	AWSEC2     string // %s is the AWS region
}

// DefaultClient returns a client that talks to the public provider endpoints.
func DefaultClient(hc *http.Client) Client {
	if hc == nil {
		hc = &http.Client{Timeout: 30 * time.Second}
	}
	return Client{
		HTTP:       hc,
		GCPCompute: "https://compute.googleapis.com/compute/v1/projects/%s/aggregated/instances",
		GCPToken:   "https://oauth2.googleapis.com/token",
		AWSEC2:     "https://ec2.%s.amazonaws.com/",
	}
}

// Discover lists the VMs of one cloud account. A non-empty region overrides the account's default region.
// Errors never contain credential values.
func (c Client) Discover(ctx context.Context, provider string, fields map[string]string, region string) ([]Instance, error) {
	var (
		out []Instance
		err error
	)
	switch provider {
	case "gcp":
		out, err = c.gcp(ctx, fields, region)
	case "aws":
		if region == "" {
			region = fields["region"]
		}
		if region == "" {
			region = "us-east-1"
		}
		// The region becomes part of the endpoint host name, so only a real AWS region is accepted.
		if !awsRegionRe.MatchString(region) {
			return nil, fmt.Errorf("invalid AWS region %q", region)
		}
		out, err = c.aws(ctx, fields, region)
	default:
		return nil, ErrUnsupported
	}
	if err != nil {
		return nil, scrub(provider, fields, err)
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].Zone != out[j].Zone {
			return out[i].Zone < out[j].Zone
		}
		return out[i].Name < out[j].Name
	})
	return out, nil
}

// ---- GCP Compute Engine

type gceInstance struct {
	ID                string            `json:"id"`
	Name              string            `json:"name"`
	Zone              string            `json:"zone"`
	MachineType       string            `json:"machineType"`
	Status            string            `json:"status"`
	Labels            map[string]string `json:"labels"`
	NetworkInterfaces []struct {
		NetworkIP     string `json:"networkIP"`
		AccessConfigs []struct {
			NatIP string `json:"natIP"`
		} `json:"accessConfigs"`
	} `json:"networkInterfaces"`
}

func (c Client) gcp(ctx context.Context, fields map[string]string, region string) ([]Instance, error) {
	token, err := terraform.GCPAccessToken(ctx, c.HTTP, c.GCPToken, fields["credentials_json"])
	if err != nil {
		return nil, err
	}
	if region == "" {
		region = fields["region"]
	}
	var out []Instance
	pageToken := ""
	for page := 0; ; page++ {
		if page == maxPages {
			return nil, errors.New("gcp: too many result pages")
		}
		u := fmt.Sprintf(c.GCPCompute, url.PathEscape(fields["project_id"])) + "?maxResults=500"
		if pageToken != "" {
			u += "&pageToken=" + url.QueryEscape(pageToken)
		}
		body, err := c.get(ctx, u, "Bearer "+token)
		if err != nil {
			return nil, err
		}
		var r struct {
			Items map[string]struct {
				Instances []gceInstance `json:"instances"`
			} `json:"items"`
			NextPageToken string `json:"nextPageToken"`
		}
		if json.Unmarshal(body, &r) != nil {
			return nil, errors.New("gcp: unexpected response")
		}
		for _, scope := range r.Items {
			for _, g := range scope.Instances {
				zone := lastSegment(g.Zone)
				if region != "" && !strings.HasPrefix(zone, region+"-") {
					continue
				}
				out = append(out, gceToInstance(g, zone))
			}
		}
		if r.NextPageToken == "" {
			return out, nil
		}
		pageToken = r.NextPageToken
	}
}

func gceToInstance(g gceInstance, zone string) Instance {
	in := Instance{
		Provider:   "gcp",
		InstanceID: g.ID,
		Name:       g.Name,
		Region:     zone[:max(strings.LastIndex(zone, "-"), 0)],
		Zone:       zone,
		Type:       lastSegment(g.MachineType),
		State:      g.Status,
		Labels:     g.Labels,
	}
	if len(g.NetworkInterfaces) > 0 {
		nic := g.NetworkInterfaces[0]
		in.PrivateIP = nic.NetworkIP
		if len(nic.AccessConfigs) > 0 {
			in.PublicIP = nic.AccessConfigs[0].NatIP
		}
	}
	return in
}

// lastSegment returns the final path element of a GCP resource URL such as .../zones/us-central1-a.
func lastSegment(s string) string {
	if i := strings.LastIndex(s, "/"); i >= 0 {
		return s[i+1:]
	}
	return s
}

// ---- AWS EC2

type ec2Instance struct {
	InstanceID   string `xml:"instanceId"`
	InstanceType string `xml:"instanceType"`
	State        string `xml:"instanceState>name"`
	PrivateIP    string `xml:"privateIpAddress"`
	PublicIP     string `xml:"ipAddress"`
	Zone         string `xml:"placement>availabilityZone"`
	Tags         []struct {
		Key   string `xml:"key"`
		Value string `xml:"value"`
	} `xml:"tagSet>item"`
}

type ec2Response struct {
	NextToken    string `xml:"nextToken"`
	Reservations []struct {
		Instances []ec2Instance `xml:"instancesSet>item"`
	} `xml:"reservationSet>item"`
}

func (c Client) aws(ctx context.Context, fields map[string]string, region string) ([]Instance, error) {
	env, err := terraform.ResolveCloudEnv(ctx, "aws", fields, c.HTTP) // assumes the role when one is configured
	if err != nil {
		return nil, err
	}
	ak, sk, sess := env["AWS_ACCESS_KEY_ID"], env["AWS_SECRET_ACCESS_KEY"], env["AWS_SESSION_TOKEN"]
	var out []Instance
	nextToken := ""
	for page := 0; ; page++ {
		if page == maxPages {
			return nil, errors.New("aws: too many result pages")
		}
		form := url.Values{"Action": {"DescribeInstances"}, "Version": {"2016-11-15"}, "MaxResults": {"1000"}}
		if nextToken != "" {
			form.Set("NextToken", nextToken)
		}
		body := form.Encode()
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, fmt.Sprintf(c.AWSEC2, url.PathEscape(region)), strings.NewReader(body))
		if err != nil {
			return nil, err
		}
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded; charset=utf-8")
		terraform.SignAWSRequest(req, []byte(body), ak, sk, sess, region, "ec2", time.Now())
		code, raw, err := c.do(req)
		if err != nil {
			return nil, err
		}
		if code != http.StatusOK {
			var e struct {
				Code string `xml:"Errors>Error>Code"`
			}
			_ = xml.Unmarshal(raw, &e) // only the code: the message can echo request details
			return nil, statusErr(code, e.Code)
		}
		var r ec2Response
		if xml.Unmarshal(raw, &r) != nil {
			return nil, errors.New("aws: unexpected response")
		}
		for _, res := range r.Reservations {
			for _, i := range res.Instances {
				out = append(out, ec2ToInstance(i, region))
			}
		}
		if r.NextToken == "" {
			return out, nil
		}
		nextToken = r.NextToken
	}
}

func ec2ToInstance(i ec2Instance, region string) Instance {
	in := Instance{
		Provider:   "aws",
		InstanceID: i.InstanceID,
		Region:     region,
		Zone:       i.Zone,
		Type:       i.InstanceType,
		State:      i.State,
		PrivateIP:  i.PrivateIP,
		PublicIP:   i.PublicIP,
		Labels:     map[string]string{},
	}
	for _, t := range i.Tags {
		in.Labels[t.Key] = t.Value
	}
	in.Name = in.Labels["Name"]
	if in.Name == "" {
		in.Name = i.InstanceID
	}
	return in
}

// ---- shared HTTP and error handling

func (c Client) get(ctx context.Context, u, authorization string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", authorization)
	req.Header.Set("Accept", "application/json")
	code, body, err := c.do(req)
	if err != nil {
		return nil, err
	}
	if code != http.StatusOK {
		var e struct {
			Error struct {
				Status string `json:"status"`
			} `json:"error"`
		}
		_ = json.Unmarshal(body, &e) // the status name only; the message can echo request details
		return nil, statusErr(code, e.Error.Status)
	}
	return body, nil
}

func (c Client) do(req *http.Request) (int, []byte, error) {
	resp, err := c.HTTP.Do(req) // #nosec G704 -- the only host that varies is the AWS region, matched by awsRegionRe before the URL is built; GCP and the EC2 host pattern are fixed
	if err != nil {
		// url.Error repeats the URL; keep the cause only.
		var ue *url.Error
		if errors.As(err, &ue) {
			err = ue.Err
		}
		return 0, nil, fmt.Errorf("request failed: %w", err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	return resp.StatusCode, b, nil
}

func statusErr(code int, detail string) error {
	msg := fmt.Sprintf("HTTP %d", code)
	if code == http.StatusUnauthorized || code == http.StatusForbidden {
		msg += " (credentials rejected)"
	}
	if detail != "" {
		msg += ": " + detail
	}
	return errors.New(msg)
}

// scrub masks every secret field value of the account in err, so a message can never leak a key.
func scrub(provider string, fields map[string]string, err error) error {
	msg := err.Error()
	if p, ok := terraform.CloudProviderByID(provider); ok {
		for _, f := range p.Fields {
			if v := fields[f.Key]; f.Secret && v != "" {
				msg = strings.ReplaceAll(msg, v, "***")
			}
		}
	}
	return errors.New(msg)
}
