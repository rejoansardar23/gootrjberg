package scenario

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/cucumber/godog"
	messages "github.com/cucumber/messages/go/v34"

	merge "github.com/rejoansardar23/gootrjberg/v9/core/template"
)

func (v *v2Steps) registerMerge(c *godog.ScenarioContext) {
	var privateKey ed25519.PrivateKey
	c.Given(`^a template merge server in "(normal|fallback)" mode with an ephemeral trusted key$`, func(ctx context.Context, mode string) error {
		pub, priv, err := ed25519.GenerateKey(rand.Reader)
		if err != nil {
			return fmt.Errorf("generate signing key: %w", err)
		}
		privateKey = priv
		env := &godog.Table{}
		for k, val := range map[string]string{
			"RBAC_TOKENS":   "alpha-key:tenant-alpha:admin,writer-key:tenant-alpha:render:write,beta-key:tenant-beta:render:read",
			"TRUSTED_KEYS":  "tenant-alpha:key-v1:" + base64.StdEncoding.EncodeToString(pub),
			"FALLBACK_ONLY": fmt.Sprint(mode == "fallback"),
		} {
			env.Rows = append(env.Rows, &messages.PickleTableRow{Cells: []*messages.PickleTableCell{{Value: "TEMPLATE_MERGE_ENGINE_" + k}, {Value: val}}})
		}
		return v.s.iHaveAGotenbergContainerWithTheFollowingEnvironmentVariables(ctx, env)
	})
	c.When(`^I submit a "(valid|async|unauthenticated|tampered)" signed merge for "([^"]+)" with policy "([^"]*)" and key "([^"]+)"$`, func(ctx context.Context, mode, id, policy, key string) error {
		if len(privateKey) != ed25519.PrivateKeySize {
			return errors.New("no trusted key configured")
		}
		m := merge.MergeManifest{SchemaVersion: merge.SchemaVersionV2, TemplateID: id, TenantID: "tenant-alpha", PolicyID: policy, SignatureKeyID: "key-v1", Async: mode == "async", Variables: map[string]string{"customer": "Acme"}}
		for _, name := range []string{"first", "second"} {
			data := merge.BuildMinimalValidPDF(name, []string{"Template merge fixture", name})
			m.Sources = append(m.Sources, merge.TemplateSource{Name: name + ".pdf", PDFBase64: base64.StdEncoding.EncodeToString(data), ExpectedSHA256: fmt.Sprintf("%x", sha256.Sum256(data))})
		}
		if _, err := m.NormalizeAndValidate(m.TenantID); err != nil {
			return fmt.Errorf("validate manifest: %w", err)
		}
		_, signature, err := merge.SignManifestEd25519(privateKey, &m)
		if err != nil {
			return fmt.Errorf("sign manifest: %w", err)
		}
		m.SignatureBase64 = signature
		if mode == "tampered" {
			m.Variables["customer"] = "changed"
		}
		raw, err := json.Marshal(m)
		if err != nil {
			return fmt.Errorf("encode manifest: %w", err)
		}
		token := "alpha-key"
		if mode == "unauthenticated" {
			token = ""
		}
		return v.post(ctx, merge.BaseRoute, m.TenantID, token, key, &godog.DocString{Content: string(raw)})
	})
	c.Then("^the signed merge audit chain verifies$", func() error {
		var result merge.CreateMergeResponse
		if err := json.Unmarshal(v.s.resp.Body.Bytes(), &result); err != nil {
			return fmt.Errorf("read merge result: %w", err)
		}
		if result.Record == nil || result.Record.ID != v.originalID || !result.Record.SignatureVerified || len(result.Record.ArtifactSHA256) != 64 {
			return errors.New("invalid signed merge record")
		}
		return merge.VerifyAuditChain(result.Record)
	})
	c.Then("^the merged document matches its SHA-256 digest$", func() error {
		pdf := v.s.resp.Body.Bytes()
		digest := fmt.Sprintf("%x", sha256.Sum256(pdf))
		if !bytes.HasPrefix(pdf, []byte("%PDF-")) || !bytes.HasSuffix(bytes.TrimSpace(pdf), []byte("%%EOF")) || v.s.resp.Header().Get(merge.HeaderArtifactSHA256) != digest || v.job["artifact_sha256"] != digest {
			return errors.New("merge artifact checksum mismatch")
		}
		return nil
	})
}
