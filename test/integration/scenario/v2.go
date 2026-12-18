package scenario

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/cucumber/godog"
)

// v2Steps holds only scenario-local HTTP observations. Its requests always
// target the current container, including cursor replays and artifact reads.
type v2Steps struct {
	s                          *scenario
	endpoint, body, originalID string
	headers                    map[string]string
	job                        map[string]any
	elapsed                    time.Duration
}

func (s *scenario) registerV2(c *godog.ScenarioContext) {
	v := &v2Steps{s: s}
	v.registerSigned(c)
	v.registerUA(c)
	v.registerMerge(c)
	v.registerWorker(c)
	v.registerGRPC(c)
	c.When(`^I post to v2 "([^"]+)" for "([^"]*)" with token "([^"]*)" and key "([^"]*)":$`, v.post)
	c.When(`^I replay the v2 submission$`, func() error { return v.send(http.MethodPost, v.endpoint, v.body, v.headers) })
	c.When(`^I fetch v2 "([^"]+)" for "([^"]+)" with token "([^"]+)"$`, v.fetch)
	c.Then(`^the v2 job matches the original submission$`, v.replayed)
	c.Then(`^the v2 response arrived within (\d+) milliseconds$`, func(ms int) error {
		if v.elapsed >= time.Duration(ms)*time.Millisecond {
			return fmt.Errorf("response took %v, limit %d ms", v.elapsed, ms)
		}
		return nil
	})
	c.Then(`^the v2 response has nonempty fields "([^"]+)"$`, v.fields)
	c.Then(`^the v2 events have type "([^"]+)" and resume after the first event$`, v.events)
	c.Then(`^the v2 PDF matches its SHA-256 digest and job checkpoints$`, v.pdf)
}

func (v *v2Steps) send(method, url, body string, headers map[string]string) error {
	start := time.Now()
	resp, err := doRequest(method, url, headers, strings.NewReader(body))
	if err != nil {
		return fmt.Errorf("request v2 route: %w", err)
	}
	v.s.resp, _, err = recordResponse(resp)
	v.elapsed = time.Since(start)
	if err != nil {
		return fmt.Errorf("read v2 response: %w", err)
	}
	if method == http.MethodPost && resp.StatusCode >= 200 && resp.StatusCode < 300 && strings.HasPrefix(resp.Header.Get("Content-Type"), "application/json") {
		v.job = nil
		if err := json.Unmarshal(v.s.resp.Body.Bytes(), &v.job); err != nil {
			return fmt.Errorf("decode v2 job: %w", err)
		}
		if record, ok := v.job["record"].(map[string]any); ok {
			v.job = record
		}
		if v.originalID == "" {
			v.originalID, _ = v.job["id"].(string)
		}
		if v.originalID == "" {
			v.originalID, _ = v.job["job_id"].(string)
		}
	}
	return nil
}

func (v *v2Steps) post(ctx context.Context, path, tenant, token, key string, doc *godog.DocString) error {
	base, err := containerHttpEndpoint(ctx, v.s.gotenbergContainer, "3000")
	if err != nil {
		return fmt.Errorf("resolve v2 server: %w", err)
	}
	v.endpoint = base + path
	v.body, err = v.s.expand(doc.Content)
	if err != nil {
		return fmt.Errorf("expand request: %w", err)
	}
	for strings.Contains(v.body, "@base64(") {
		before, rest, _ := strings.Cut(v.body, "@base64(")
		name, after, ok := strings.Cut(rest, ")")
		if !ok || !filepath.IsLocal(name) {
			return errors.New("invalid fixture path")
		}
		data, err := os.ReadFile(filepath.Join("testdata", name))
		if err != nil {
			return fmt.Errorf("read v2 fixture: %w", err)
		}
		v.body = before + base64.StdEncoding.EncodeToString(data) + after
	}
	v.headers = map[string]string{"Content-Type": "application/json", "Accept": "application/json"}
	if tenant != "" {
		v.headers["X-Tenant-ID"] = tenant
	}
	if token != "" {
		v.headers["Authorization"] = "Bearer " + token
	}
	if key != "" {
		v.headers["Idempotency-Key"] = key
	}
	return v.send(http.MethodPost, v.endpoint, v.body, v.headers)
}

func (v *v2Steps) fetch(ctx context.Context, path, tenant, token string) error {
	if v.originalID == "" {
		return errors.New("no v2 job was created")
	}
	base, err := containerHttpEndpoint(ctx, v.s.gotenbergContainer, "3000")
	if err != nil {
		return fmt.Errorf("resolve v2 server: %w", err)
	}
	v.endpoint = base + strings.ReplaceAll(path, "{id}", v.originalID)
	v.headers = map[string]string{"X-Tenant-ID": tenant, "Authorization": "Bearer " + token}
	if strings.HasSuffix(path, "/events") {
		v.headers["Accept"] = "text/event-stream"
	}
	return v.send(http.MethodGet, v.endpoint, "", v.headers)
}

func (v *v2Steps) replayed() error {
	if v.originalID == "" || (v.job["id"] != v.originalID && v.job["job_id"] != v.originalID) {
		return errors.New("replay returned a different job")
	}
	return nil
}

func (v *v2Steps) fields(names string) error {
	var obj map[string]any
	if err := json.Unmarshal(v.s.resp.Body.Bytes(), &obj); err != nil {
		return fmt.Errorf("decode v2 fields: %w", err)
	}
	for name := range strings.SplitSeq(names, ",") {
		if val, ok := obj[name].(string); !ok || val == "" {
			return fmt.Errorf("empty field %s", name)
		}
	}
	return nil
}

func (v *v2Steps) eventIDs(kind string) ([]string, error) {
	if v.s.resp.Code != http.StatusOK || !strings.HasPrefix(v.s.resp.Header().Get("Content-Type"), "text/event-stream") {
		return nil, fmt.Errorf("expected event stream, got HTTP %d", v.s.resp.Code)
	}
	var ids []string
	var id string
	for line := range strings.SplitSeq(v.s.resp.Body.String(), "\n") {
		if val, ok := strings.CutPrefix(line, "id:"); ok {
			id = strings.TrimSpace(val)
		}
		data, ok := strings.CutPrefix(line, "data:")
		if !ok {
			continue
		}
		var e struct{ ID, Type, SpecVersion string }
		if err := json.Unmarshal([]byte(data), &e); err != nil {
			return nil, fmt.Errorf("decode v2 event: %w", err)
		}
		validEventID := e.ID == id
		if kind == "com.signet.r01.grpc_streaming.v1" {
			validEventID = strings.HasPrefix(e.ID, v.originalID+"-cp-")
		}
		if id == "" || !validEventID || e.Type != kind || e.SpecVersion != "1.0" || slices.Contains(ids, id) {
			return nil, fmt.Errorf("unexpected or duplicate CloudEvent %q of type %q", id, e.Type)
		}
		ids = append(ids, id)
		id = ""
	}
	return ids, nil
}

func (v *v2Steps) events(kind string) error {
	ids, err := v.eventIDs(kind)
	if err != nil {
		return err
	}
	if len(ids) < 2 {
		return fmt.Errorf("expected progress events, got %d", len(ids))
	}
	v.headers["Last-Event-ID"] = ids[0]
	if err := v.send(http.MethodGet, v.endpoint, "", v.headers); err != nil {
		return err
	}
	tail, err := v.eventIDs(kind)
	if err != nil {
		return err
	}
	if !slices.Equal(ids[1:], tail) {
		return fmt.Errorf("bad cursor replay: expected %v, got %v", ids[1:], tail)
	}
	return nil
}

func (v *v2Steps) pdf() error {
	data := v.s.resp.Body.Bytes()
	sum := fmt.Sprintf("%x", sha256.Sum256(data))
	if !bytes.HasPrefix(data, []byte("%PDF-")) || v.s.resp.Header().Get("X-Content-SHA256") != sum || v.job["pdf_sha256"] != sum {
		return errors.New("artifact does not match response and job digests")
	}
	cps, ok := v.job["checkpoints"].([]any)
	if !ok || len(cps) < 2 {
		return errors.New("missing job checkpoints")
	}
	var prev, stage string
	for i, raw := range cps {
		cp, _ := raw.(map[string]any)
		digest, _ := cp["checksum"].(string)
		if cp["sequence"] != float64(i+1) || len(digest) != 64 || (i > 0 && cp["from"] != stage) {
			return fmt.Errorf("invalid checkpoint %d", i+1)
		}
		if i == len(cps)-1 && (v.job["audit_checksum"] != digest || v.job["prev_checksum"] != prev) {
			return errors.New("broken final checkpoint link")
		}
		prev = digest
		stage, _ = cp["to"].(string)
	}
	return nil
}
