package cleanup

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"
)

type Synapse struct {
	server, domain, service, token string
	client                         *http.Client
}

func NewSynapse(server, domain, service, token string) (*Synapse, error) {
	u, err := url.Parse(server)
	if err != nil || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || (u.Path != "" && u.Path != "/") ||
		(u.Scheme != "https" && !(u.Scheme == "http" && net.ParseIP(u.Hostname()).IsLoopback())) {
		return nil, errors.New("use an HTTPS Synapse origin or a loopback HTTP address")
	}
	if domain == "" || strings.ContainsAny(domain, "/@?# \r\n") || service == "" || token == "" {
		return nil, errors.New("Matrix domain, application service ID and SYNAPSE_ADMIN_TOKEN are required")
	}
	return &Synapse{server: strings.TrimSuffix(server, "/"), domain: domain, service: service, token: token, client: &http.Client{
		Timeout: 15 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}, nil
}

func (s *Synapse) MXID(c Candidate) string { return fmt.Sprintf("@max_%d:%s", c.UID, s.domain) }

func (s *Synapse) request(ctx context.Context, path string, out any) error {
	method := http.MethodGet
	var body io.Reader
	if out == nil {
		method = http.MethodPost
		body = strings.NewReader(`{"erase":false}`)
	}
	req, err := http.NewRequestWithContext(ctx, method, s.server+"/_synapse/admin/"+path, body)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+s.token)
	req.Header.Set("Content-Type", "application/json")
	resp, err := s.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("Synapse returned HTTP %d", resp.StatusCode)
	}
	if out != nil {
		data, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
		if err != nil {
			return err
		}
		return json.Unmarshal(data, out)
	}
	return nil
}

// Check both provenance and current room memberships. An invite to another
// room also protects the account. Missing response fields fail closed.
func (s *Synapse) Eligible(ctx context.Context, c Candidate) (bool, error) {
	if c.UID <= 0 || !strings.HasPrefix(c.Room, "!") {
		return false, nil
	}
	mxid := s.MXID(c)
	user := url.PathEscape(mxid)
	var info struct {
		Name               string
		AppserviceID       string `json:"appservice_id"`
		Admin, Deactivated *bool
		ThreePIDs          []json.RawMessage `json:"threepids"`
		ExternalIDs        []json.RawMessage `json:"external_ids"`
	}
	if err := s.request(ctx, "v2/users/"+user, &info); err != nil {
		return false, err
	}
	if info.Name != mxid || info.AppserviceID != s.service || info.Admin == nil || *info.Admin ||
		info.Deactivated == nil || *info.Deactivated || info.ThreePIDs == nil || len(info.ThreePIDs) > 0 || info.ExternalIDs == nil || len(info.ExternalIDs) > 0 {
		return false, nil
	}
	// A signed ghost has a persistent Matrix identity even after leaving a
	// portal. Require positive confirmation that there are no devices.
	var devices struct {
		Total   *int              `json:"total"`
		Devices []json.RawMessage `json:"devices"`
	}
	if err := s.request(ctx, "v2/users/"+user+"/devices", &devices); err != nil {
		return false, err
	}
	if devices.Total == nil || *devices.Total != 0 || devices.Devices == nil || len(devices.Devices) != 0 {
		return false, nil
	}
	var rooms struct{ Memberships map[string]string }
	if err := s.request(ctx, "v1/users/"+user+"/memberships", &rooms); err != nil {
		return false, err
	}
	if rooms.Memberships[c.Room] != "join" {
		return false, nil
	}
	for room, state := range rooms.Memberships {
		if room != c.Room && state != "leave" {
			return false, nil
		}
	}
	return true, nil
}

// Deactivate checks an exact, explicitly selected ID and room, never a batch.
func (s *Synapse) Deactivate(ctx context.Context, candidates []Candidate, mxid, room string) error {
	for _, c := range candidates {
		if s.MXID(c) != mxid || c.Room != room {
			continue
		}
		ok, err := s.Eligible(ctx, c)
		if err != nil {
			return err
		}
		if !ok {
			break
		}
		return s.request(ctx, "v1/deactivate/"+url.PathEscape(mxid), nil)
	}
	return errors.New("account or room is not eligible for deactivation")
}
