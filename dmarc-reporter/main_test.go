package main

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/base64"
	"strings"
	"testing"
)

func TestParseReportContent(t *testing.T) {
	content := []byte(`<?xml version="1.0"?>
<feedback>
  <report_metadata><org_name>Example Mail</org_name><report_id>report-1</report_id></report_metadata>
  <policy_published><domain>example.com</domain></policy_published>
  <record><row><source_ip>192.0.2.10</source_ip><count>2</count>
    <policy_evaluated><disposition>none</disposition><dkim>pass</dkim><spf>fail</spf></policy_evaluated>
  </row><identifiers><header_from>example.com</header_from></identifiers></record>
</feedback>`)

	reports, err := parseReportContent(content, "application/xml")
	if err != nil {
		t.Fatalf("parseReportContent() error = %v", err)
	}
	if len(reports) != 1 {
		t.Fatalf("got %d reports, want 1", len(reports))
	}
	if reports[0].Metadata.ReportID != "report-1" || reports[0].Policy.Domain != "example.com" {
		t.Fatalf("unexpected report metadata: %+v", reports[0])
	}
	got := formatReportWithLookup(reports[0], func(context.Context, string) ([]string, error) {
		return []string{"mail.example.net."}, nil
	})
	if !strings.Contains(got, "2 total, 2 with DKIM or SPF pass, 0 rejected") {
		t.Fatalf("formatted report missing summary: %s", got)
	}
	if !strings.Contains(got, "192.0.2.10 (mail.example.net)") {
		t.Fatalf("formatted report missing source hostname: %s", got)
	}
	if strings.Contains(got, "example.com") || strings.Contains(got, "report-1") {
		t.Fatalf("formatted report should omit the domain and report ID: %s", got)
	}
}

func TestParseReportContentIgnoresNonReport(t *testing.T) {
	reports, err := parseReportContent([]byte("ordinary email text"), "text/plain")
	if err != nil {
		t.Fatalf("parseReportContent() error = %v", err)
	}
	if len(reports) != 0 {
		t.Fatalf("got %d reports, want none", len(reports))
	}
}

func TestParseMIMEContentReadsZIPAttachmentByFilename(t *testing.T) {
	var archive bytes.Buffer
	writer := zip.NewWriter(&archive)
	file, err := writer.Create("report.xml")
	if err != nil {
		t.Fatal(err)
	}
	_, err = file.Write([]byte(`<feedback>
  <report_metadata><org_name>Example Mail</org_name><report_id>report-zip</report_id></report_metadata>
  <policy_published><domain>example.com</domain></policy_published>
  <record><row><source_ip>192.0.2.10</source_ip><count>1</count>
    <policy_evaluated><disposition>none</disposition><dkim>pass</dkim><spf>pass</spf></policy_evaluated>
  </row></record>
</feedback>`))
	if err != nil {
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}

	reports, err := parseMIMEContent(archive.Bytes(), "application/octet-stream", "report.zip")
	if err != nil {
		t.Fatalf("parseMIMEContent() error = %v", err)
	}
	if len(reports) != 1 || reports[0].Metadata.ReportID != "report-zip" {
		t.Fatalf("unexpected reports: %+v", reports)
	}

	encoded := []byte(base64.StdEncoding.EncodeToString(archive.Bytes()))
	reports, err = parseMIMEContent(encoded, "application/zip", "report.zip")
	if err != nil {
		t.Fatalf("parseMIMEContent() with base64 payload error = %v", err)
	}
	if len(reports) != 1 || reports[0].Metadata.ReportID != "report-zip" {
		t.Fatalf("unexpected reports from base64 payload: %+v", reports)
	}
}

func TestLoadConfigSetsDistinctDestinationFolders(t *testing.T) {
	t.Setenv("IMAP_HOST", "imap.example.com")
	t.Setenv("IMAP_USERNAME", "dmarc@example.com")
	t.Setenv("IMAP_PASSWORD", "secret")
	t.Setenv("GOTIFY_URL", "https://gotify.example.com")
	t.Setenv("GOTIFY_TOKEN", "token")
	t.Setenv("IMAP_FOLDER", "INBOX")
	t.Setenv("IMAP_SUCCESS_FOLDER", "")
	t.Setenv("IMAP_FAILURE_FOLDER", "")
	t.Setenv("MERGE_SOURCE_DOMAINS", " Mail-Out.OVH.NET, example.org ")

	cfg, err := loadConfig()
	if err != nil {
		t.Fatalf("loadConfig() error = %v", err)
	}
	if cfg.successFolder != "DMARC-Processed" || cfg.failureFolder != "DMARC-Failed" {
		t.Fatalf("unexpected destination folders: success=%q failure=%q", cfg.successFolder, cfg.failureFolder)
	}
	if got := strings.Join(cfg.mergeSourceDomains, ","); got != "mail-out.ovh.net,example.org" {
		t.Fatalf("unexpected merged source domains: %q", got)
	}

	t.Setenv("IMAP_FAILURE_FOLDER", "INBOX")
	if _, err := loadConfig(); err == nil {
		t.Fatal("loadConfig() accepted a failure folder equal to the source folder")
	}
}

func TestFormatReportMergesConfiguredSourceDomains(t *testing.T) {
	content := []byte(`<feedback>
  <report_metadata><org_name>Google</org_name><report_id>report-domains</report_id></report_metadata>
  <policy_published><domain>example.com</domain></policy_published>
  <record><row><source_ip>192.0.2.1</source_ip><count>2</count>
    <policy_evaluated><disposition>none</disposition><dkim>pass</dkim><spf>pass</spf></policy_evaluated>
  </row></record>
  <record><row><source_ip>192.0.2.2</source_ip><count>3</count>
    <policy_evaluated><disposition>reject</disposition><dkim>fail</dkim><spf>fail</spf></policy_evaluated>
  </row></record>
  <record><row><source_ip>192.0.2.3</source_ip><count>1</count>
    <policy_evaluated><disposition>none</disposition><dkim>pass</dkim><spf>pass</spf></policy_evaluated>
  </row></record>
</feedback>`)
	reports, err := parseReportContent(content, "application/xml")
	if err != nil {
		t.Fatalf("parseReportContent() error = %v", err)
	}

	got := formatReportWithDomainsAndLookup(reports[0], []string{"mail-out.ovh.net"}, func(_ context.Context, ip string) ([]string, error) {
		switch ip {
		case "192.0.2.1":
			return []string{"17.mo559.mail-out.ovh.net."}, nil
		case "192.0.2.2":
			return []string{"6.mo630.mail-out.ovh.net."}, nil
		default:
			return []string{"mail.example.net."}, nil
		}
	})
	for _, expected := range []string{
		"- mail-out.ovh.net: 5 message(s), 2 with DKIM or SPF pass, 3 rejected; 2 source(s):",
		"192.0.2.1 (17.mo559.mail-out.ovh.net) x2",
		"192.0.2.2 (6.mo630.mail-out.ovh.net) x3",
		"- 192.0.2.3 (mail.example.net): 1 message(s)",
	} {
		if !strings.Contains(got, expected) {
			t.Errorf("formatted report missing %q:\n%s", expected, got)
		}
	}
	if strings.Contains(got, "- 192.0.2.1 (") || strings.Contains(got, "- 192.0.2.2 (") {
		t.Errorf("merged sources also appeared as individual rows:\n%s", got)
	}
}

func TestParseDomainsAndMatchHostBoundaries(t *testing.T) {
	domains := parseDomains(" MAIL-OUT.OVH.NET, example.org., , ")
	if got := strings.Join(domains, ","); got != "mail-out.ovh.net,example.org" {
		t.Fatalf("parseDomains() = %q", got)
	}
	if got := matchingDomain("17.mo559.mail-out.ovh.net.", domains); got != "mail-out.ovh.net" {
		t.Fatalf("matchingDomain() = %q, want mail-out.ovh.net", got)
	}
	if got := matchingDomain("mail-out.ovh.net.attacker.example", domains); got != "" {
		t.Fatalf("matchingDomain() matched unrelated suffix: %q", got)
	}
}
