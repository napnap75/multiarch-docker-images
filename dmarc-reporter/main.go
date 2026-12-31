package main

import (
	"archive/zip"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/tls"
	"encoding/base64"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"log"
	"mime"
	"mime/multipart"
	"mime/quotedprintable"
	"net"
	"net/http"
	"net/mail"
	"net/url"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/emersion/go-imap"
	"github.com/emersion/go-imap/client"
)

type config struct {
	imapHost           string
	imapPort           string
	imapUsername       string
	imapPassword       string
	imapFolder         string
	successFolder      string
	failureFolder      string
	gotifyURL          string
	gotifyToken        string
	pollInterval       time.Duration
	gotifyPriority     int
	mergeSourceDomains []string
}

type dmarcReport struct {
	Metadata struct {
		OrgName   string `xml:"org_name"`
		Email     string `xml:"email"`
		ReportID  string `xml:"report_id"`
		DateRange struct {
			Begin int64 `xml:"begin"`
			End   int64 `xml:"end"`
		} `xml:"date_range"`
	} `xml:"report_metadata"`
	Policy struct {
		Domain string `xml:"domain"`
	} `xml:"policy_published"`
	Records []struct {
		Row struct {
			SourceIP string `xml:"source_ip"`
			Count    int    `xml:"count"`
			Policy   struct {
				Disposition string `xml:"disposition"`
				DKIM        string `xml:"dkim"`
				SPF         string `xml:"spf"`
			} `xml:"policy_evaluated"`
		} `xml:"row"`
		Identifiers struct {
			HeaderFrom string `xml:"header_from"`
		} `xml:"identifiers"`
	} `xml:"record"`
}

type gotifyMessage struct {
	Title    string `json:"title"`
	Message  string `json:"message"`
	Priority int    `json:"priority"`
}

type reverseLookup func(context.Context, string) ([]string, error)

func main() {
	cfg, err := loadConfig()
	if err != nil {
		log.Fatal(err)
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	client := &http.Client{Timeout: 15 * time.Second}
	log.Printf("starting DMARC reporter; polling %s/%s every %s", cfg.imapHost, cfg.imapFolder, cfg.pollInterval)

	for {
		if err := poll(ctx, cfg, client); err != nil && ctx.Err() == nil {
			log.Printf("poll failed: %v", err)
		}

		timer := time.NewTimer(cfg.pollInterval)
		select {
		case <-ctx.Done():
			timer.Stop()
			log.Print("shutting down")
			return
		case <-timer.C:
		}
	}
}

func loadConfig() (config, error) {
	cfg := config{
		imapHost:           strings.TrimSpace(os.Getenv("IMAP_HOST")),
		imapPort:           strings.TrimSpace(os.Getenv("IMAP_PORT")),
		imapUsername:       os.Getenv("IMAP_USERNAME"),
		imapPassword:       os.Getenv("IMAP_PASSWORD"),
		imapFolder:         strings.TrimSpace(os.Getenv("IMAP_FOLDER")),
		successFolder:      strings.TrimSpace(os.Getenv("IMAP_SUCCESS_FOLDER")),
		failureFolder:      strings.TrimSpace(os.Getenv("IMAP_FAILURE_FOLDER")),
		gotifyURL:          strings.TrimRight(strings.TrimSpace(os.Getenv("GOTIFY_URL")), "/"),
		gotifyToken:        os.Getenv("GOTIFY_TOKEN"),
		mergeSourceDomains: parseDomains(os.Getenv("MERGE_SOURCE_DOMAINS")),
	}
	if cfg.imapHost == "" || cfg.imapUsername == "" || cfg.imapPassword == "" ||
		cfg.gotifyURL == "" || cfg.gotifyToken == "" {
		return config{}, errors.New("IMAP_HOST, IMAP_USERNAME, IMAP_PASSWORD, GOTIFY_URL, and GOTIFY_TOKEN are required")
	}
	if cfg.imapPort == "" {
		cfg.imapPort = "993"
	}
	if cfg.imapFolder == "" {
		cfg.imapFolder = "INBOX"
	}
	if cfg.successFolder == "" {
		cfg.successFolder = "DMARC-Processed"
	}
	if cfg.failureFolder == "" {
		cfg.failureFolder = "DMARC-Failed"
	}
	if strings.EqualFold(cfg.imapFolder, cfg.successFolder) ||
		strings.EqualFold(cfg.imapFolder, cfg.failureFolder) ||
		strings.EqualFold(cfg.successFolder, cfg.failureFolder) {
		return config{}, errors.New("IMAP_FOLDER, IMAP_SUCCESS_FOLDER, and IMAP_FAILURE_FOLDER must be different folders")
	}

	cfg.pollInterval = 5 * time.Minute
	if value := strings.TrimSpace(os.Getenv("POLL_INTERVAL")); value != "" {
		interval, err := time.ParseDuration(value)
		if err != nil || interval <= 0 {
			return config{}, fmt.Errorf("POLL_INTERVAL must be a positive duration: %q", value)
		}
		cfg.pollInterval = interval
	}

	cfg.gotifyPriority = 5
	if value := strings.TrimSpace(os.Getenv("GOTIFY_PRIORITY")); value != "" {
		priority, err := strconv.Atoi(value)
		if err != nil || priority < 0 {
			return config{}, fmt.Errorf("GOTIFY_PRIORITY must be a non-negative integer: %q", value)
		}
		cfg.gotifyPriority = priority
	}
	if _, err := url.ParseRequestURI(cfg.gotifyURL); err != nil {
		return config{}, fmt.Errorf("GOTIFY_URL is invalid: %w", err)
	}
	return cfg, nil
}

func poll(ctx context.Context, cfg config, httpClient *http.Client) error {
	address := net.JoinHostPort(cfg.imapHost, cfg.imapPort)
	imapClient, err := client.DialTLS(address, &tls.Config{MinVersion: tls.VersionTLS12})
	if err != nil {
		return fmt.Errorf("connect to IMAP server: %w", err)
	}
	defer func() {
		if err := imapClient.Logout(); err != nil {
			log.Printf("IMAP logout failed: %v", err)
		}
	}()

	if err := imapClient.Login(cfg.imapUsername, cfg.imapPassword); err != nil {
		return fmt.Errorf("log in to IMAP server: %w", err)
	}
	if _, err := imapClient.Select(cfg.imapFolder, false); err != nil {
		return fmt.Errorf("select IMAP folder %q: %w", cfg.imapFolder, err)
	}

	ids, err := imapClient.UidSearch(&imap.SearchCriteria{WithoutFlags: []string{imap.SeenFlag}})
	if err != nil {
		return fmt.Errorf("search for unread messages: %w", err)
	}
	if len(ids) == 0 {
		return nil
	}

	seqSet := new(imap.SeqSet)
	seqSet.AddNum(ids...)
	section := &imap.BodySectionName{Peek: true}
	messages := make(chan *imap.Message, len(ids))
	if err := imapClient.UidFetch(seqSet, []imap.FetchItem{imap.FetchUid, section.FetchItem()}, messages); err != nil {
		return fmt.Errorf("fetch unread messages: %w", err)
	}

	for message := range messages {
		if err := ctx.Err(); err != nil {
			return err
		}
		uid := message.Uid
		if uid == 0 {
			return errors.New("IMAP server returned a message without a UID")
		}
		body := message.GetBody(section)
		if body == nil {
			if err := moveToFailure(imapClient, uid, cfg, errors.New("message has no body")); err != nil {
				return err
			}
			continue
		}

		reports, err := reportsFromMessage(body)
		if err != nil {
			if err := moveToFailure(imapClient, uid, cfg, fmt.Errorf("read message: %w", err)); err != nil {
				return err
			}
			continue
		}
		failed := false
		for _, report := range reports {
			if sendErr := sendReport(ctx, httpClient, cfg, report); sendErr != nil {
				if err := moveToFailure(imapClient, uid, cfg, fmt.Errorf("send report: %w", sendErr)); err != nil {
					return err
				}
				failed = true
				break
			}
		}
		if failed {
			continue
		}
		if err := markSeen(imapClient, uid); err != nil {
			if err := moveToFailure(imapClient, uid, cfg, fmt.Errorf("mark message read: %w", err)); err != nil {
				return err
			}
			continue
		}
		if err := moveMessage(imapClient, uid, cfg.successFolder); err != nil {
			resetErr := markUnread(imapClient, uid)
			if resetErr != nil {
				return errors.Join(
					fmt.Errorf("move successfully processed message UID %d to %q: %w", uid, cfg.successFolder, err),
					fmt.Errorf("mark message unread after failed move: %w", resetErr),
				)
			}
			return fmt.Errorf("move successfully processed message UID %d to %q: %w", uid, cfg.successFolder, err)
		}
	}
	return nil
}

func markSeen(imapClient *client.Client, uid uint32) error {
	seqSet := new(imap.SeqSet)
	seqSet.AddNum(uid)
	return imapClient.UidStore(seqSet, imap.AddFlags, []interface{}{imap.SeenFlag}, nil)
}

func markUnread(imapClient *client.Client, uid uint32) error {
	seqSet := new(imap.SeqSet)
	seqSet.AddNum(uid)
	return imapClient.UidStore(seqSet, imap.RemoveFlags, []interface{}{imap.SeenFlag}, nil)
}

func moveMessage(imapClient *client.Client, uid uint32, destination string) error {
	seqSet := new(imap.SeqSet)
	seqSet.AddNum(uid)
	return imapClient.UidMove(seqSet, destination)
}

func moveToFailure(imapClient *client.Client, uid uint32, cfg config, cause error) error {
	if err := markUnread(imapClient, uid); err != nil {
		return fmt.Errorf("message UID %d failed (%v), and could not be marked unread: %w", uid, cause, err)
	}
	if err := moveMessage(imapClient, uid, cfg.failureFolder); err != nil {
		return fmt.Errorf("message UID %d failed (%v), and could not be moved to %q: %w", uid, cause, cfg.failureFolder, err)
	}
	log.Printf("message UID %d moved to failure folder %q: %v", uid, cfg.failureFolder, cause)
	return nil
}

func reportsFromMessage(body io.Reader) ([]dmarcReport, error) {
	message, err := mail.ReadMessage(body)
	if err != nil {
		return nil, fmt.Errorf("parse email: %w", err)
	}
	content, err := io.ReadAll(message.Body)
	if err != nil {
		return nil, fmt.Errorf("read email body: %w", err)
	}
	return parseReportContent(content, message.Header.Get("Content-Type"))
}

func reportsFromParts(reader *multipart.Reader) ([]dmarcReport, error) {
	var reports []dmarcReport
	for {
		part, err := reader.NextPart()
		if errors.Is(err, io.EOF) {
			return reports, nil
		}
		if err != nil {
			return nil, fmt.Errorf("read MIME part: %w", err)
		}

		content, err := io.ReadAll(part)
		if err != nil {
			part.Close()
			return nil, fmt.Errorf("read MIME attachment: %w", err)
		}
		contentType := part.Header.Get("Content-Type")
		disposition, dispositionParams, _ := mime.ParseMediaType(part.Header.Get("Content-Disposition"))
		filename := dispositionParams["filename"]
		encoding := strings.ToLower(strings.TrimSpace(part.Header.Get("Content-Transfer-Encoding")))
		switch encoding {
		case "base64":
			decoded, err := io.ReadAll(base64.NewDecoder(base64.StdEncoding, bytes.NewReader(content)))
			if err != nil {
				return nil, fmt.Errorf("decode base64 MIME part: %w", err)
			}
			content = decoded
		case "quoted-printable":
			decoded, err := io.ReadAll(quotedprintable.NewReader(bytes.NewReader(content)))
			if err != nil {
				return nil, fmt.Errorf("decode quoted-printable MIME part: %w", err)
			}
			content = decoded
		}
		if disposition == "attachment" && filename == "" {
			filename = dispositionParams["name"]
		}
		parsed, err := parseMIMEContent(content, contentType, filename)
		if err != nil {
			return nil, err
		}
		reports = append(reports, parsed...)
		if err := part.Close(); err != nil {
			return nil, fmt.Errorf("close MIME part: %w", err)
		}
	}
}

func parseReportContent(content []byte, contentType string) ([]dmarcReport, error) {
	return parseMIMEContent(content, contentType, "")
}

func parseMIMEContent(content []byte, contentType, filename string) ([]dmarcReport, error) {
	mediaType, params, _ := mime.ParseMediaType(contentType)
	if filename == "" {
		filename = params["name"]
	}
	if strings.HasPrefix(mediaType, "multipart/") {
		reader := multipart.NewReader(bytes.NewReader(content), params["boundary"])
		return reportsFromParts(reader)
	}

	var xmlFiles [][]byte
	switch {
	case mediaType == "application/zip" || mediaType == "application/x-zip-compressed" ||
		strings.HasSuffix(strings.ToLower(filename), ".zip"):
		archive, err := zip.NewReader(bytes.NewReader(content), int64(len(content)))
		if err != nil {
			decoded, decodeErr := decodeBase64Payload(content)
			if decodeErr == nil {
				archive, err = zip.NewReader(bytes.NewReader(decoded), int64(len(decoded)))
			}
			if err != nil {
				return nil, fmt.Errorf("open ZIP report attachment: %w", err)
			}
		}
		for _, file := range archive.File {
			filename := strings.ToLower(file.Name)
			if !strings.HasSuffix(filename, ".xml") && !strings.HasSuffix(filename, ".xml.gz") {
				continue
			}
			reader, err := file.Open()
			if err != nil {
				return nil, fmt.Errorf("open XML file %q in ZIP: %w", file.Name, err)
			}
			data, readErr := io.ReadAll(reader)
			closeErr := reader.Close()
			if readErr != nil {
				return nil, fmt.Errorf("read XML file %q in ZIP: %w", file.Name, readErr)
			}
			if closeErr != nil {
				return nil, fmt.Errorf("close XML file %q in ZIP: %w", file.Name, closeErr)
			}
			if strings.HasSuffix(filename, ".gz") {
				gzipReader, err := gzip.NewReader(bytes.NewReader(data))
				if err != nil {
					return nil, fmt.Errorf("open gzip XML file %q in ZIP: %w", file.Name, err)
				}
				data, readErr = io.ReadAll(gzipReader)
				closeErr = gzipReader.Close()
				if readErr != nil {
					return nil, fmt.Errorf("read gzip XML file %q in ZIP: %w", file.Name, readErr)
				}
				if closeErr != nil {
					return nil, fmt.Errorf("close gzip XML file %q in ZIP: %w", file.Name, closeErr)
				}
			}
			xmlFiles = append(xmlFiles, data)
		}
	case mediaType == "application/gzip" || mediaType == "application/x-gzip" ||
		strings.HasSuffix(strings.ToLower(filename), ".gz"):
		reader, err := gzip.NewReader(bytes.NewReader(content))
		if err != nil {
			return nil, fmt.Errorf("open gzip report attachment: %w", err)
		}
		data, readErr := io.ReadAll(reader)
		closeErr := reader.Close()
		if readErr != nil {
			return nil, fmt.Errorf("read gzip report attachment: %w", readErr)
		}
		if closeErr != nil {
			return nil, fmt.Errorf("close gzip report attachment: %w", closeErr)
		}
		xmlFiles = append(xmlFiles, data)
	case mediaType == "application/xml" || mediaType == "text/xml" || looksLikeXML(content):
		xmlFiles = append(xmlFiles, content)
	default:
		return nil, nil
	}

	var reports []dmarcReport
	for _, xmlData := range xmlFiles {
		var report dmarcReport
		if err := xml.Unmarshal(xmlData, &report); err != nil {
			return nil, fmt.Errorf("parse DMARC XML report: %w", err)
		}
		if len(report.Records) == 0 || report.Metadata.ReportID == "" {
			continue
		}
		reports = append(reports, report)
	}
	return reports, nil
}

func decodeBase64Payload(content []byte) ([]byte, error) {
	encoded := bytes.Join(bytes.Fields(content), nil)
	encodings := []*base64.Encoding{
		base64.StdEncoding,
		base64.RawStdEncoding,
		base64.URLEncoding,
		base64.RawURLEncoding,
	}
	for _, encoding := range encodings {
		decoded, err := encoding.DecodeString(string(encoded))
		if err == nil {
			return decoded, nil
		}
	}
	return nil, errors.New("content is not valid base64")
}

func looksLikeXML(content []byte) bool {
	trimmed := bytes.TrimSpace(content)
	return bytes.HasPrefix(trimmed, []byte("<?xml")) || bytes.HasPrefix(trimmed, []byte("<feedback"))
}

func sendReport(ctx context.Context, httpClient *http.Client, cfg config, report dmarcReport) error {
	message := gotifyMessage{
		Title:    "DMARC report",
		Message:  formatReportWithDomains(report, cfg.mergeSourceDomains),
		Priority: cfg.gotifyPriority,
	}
	payload, err := json.Marshal(message)
	if err != nil {
		return fmt.Errorf("encode Gotify message: %w", err)
	}

	endpoint := cfg.gotifyURL + "/message?token=" + url.QueryEscape(cfg.gotifyToken)
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(payload))
	if err != nil {
		return fmt.Errorf("create Gotify request: %w", err)
	}
	request.Header.Set("Content-Type", "application/json")
	response, err := httpClient.Do(request)
	if err != nil {
		return fmt.Errorf("post to Gotify: %w", err)
	}
	defer response.Body.Close()
	if response.StatusCode < http.StatusOK || response.StatusCode >= http.StatusMultipleChoices {
		detail, _ := io.ReadAll(io.LimitReader(response.Body, 4096))
		return fmt.Errorf("Gotify returned %s: %s", response.Status, strings.TrimSpace(string(detail)))
	}
	return nil
}

func formatReportWithLookup(report dmarcReport, lookup reverseLookup) string {
	return formatReportWithDomainsAndLookup(report, nil, lookup)
}

func formatReportWithDomains(report dmarcReport, domains []string) string {
	return formatReportWithDomainsAndLookup(report, domains, func(ctx context.Context, ip string) ([]string, error) {
		return net.DefaultResolver.LookupAddr(ctx, ip)
	})
}

type sourceGroup struct {
	domain        string
	total         int
	passed        int
	rejected      int
	addressCounts map[string]int
	addressOrder  []string
	rowIndex      int
}

func formatReportWithDomainsAndLookup(report dmarcReport, domains []string, lookup reverseLookup) string {
	var total, passed, rejected int
	var rows []string
	hostnames := make(map[string]string)
	groups := make(map[string]*sourceGroup)
	var groupOrder []*sourceGroup
	for _, record := range report.Records {
		count := record.Row.Count
		total += count
		recordPassed := 0
		if record.Row.Policy.DKIM == "pass" || record.Row.Policy.SPF == "pass" {
			passed += count
			recordPassed = count
		}
		recordRejected := 0
		if record.Row.Policy.Disposition == "reject" {
			rejected += count
			recordRejected = count
		}
		hostname, ok := hostnames[record.Row.SourceIP]
		if !ok {
			lookupCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			names, err := lookup(lookupCtx, record.Row.SourceIP)
			cancel()
			hostname = "hostname unavailable"
			if err == nil && len(names) > 0 {
				hostname = strings.TrimSuffix(names[0], ".")
			}
			hostnames[record.Row.SourceIP] = hostname
		}
		if domain := matchingDomain(hostname, domains); domain != "" {
			group := groups[domain]
			if group == nil {
				group = &sourceGroup{
					domain:        domain,
					addressCounts: make(map[string]int),
					rowIndex:      len(rows),
				}
				groups[domain] = group
				groupOrder = append(groupOrder, group)
				rows = append(rows, "")
			}
			group.total += count
			group.passed += recordPassed
			group.rejected += recordRejected
			address := record.Row.SourceIP + " (" + hostname + ")"
			if _, exists := group.addressCounts[address]; !exists {
				group.addressOrder = append(group.addressOrder, address)
			}
			group.addressCounts[address] += count
			continue
		}
		rows = append(rows, fmt.Sprintf(
			"- %s (%s): %d message(s), DKIM %s, SPF %s, disposition %s",
			record.Row.SourceIP, hostname, count, record.Row.Policy.DKIM,
			record.Row.Policy.SPF, record.Row.Policy.Disposition,
		))
	}
	for _, group := range groupOrder {
		rows[group.rowIndex] = fmt.Sprintf(
			"- %s: %d message(s), %d with DKIM or SPF pass, %d rejected",
			group.domain, group.total, group.passed, group.rejected)
	}

	begin := time.Unix(report.Metadata.DateRange.Begin, 0).UTC().Format("2006-01-02 15:04 UTC")
	end := time.Unix(report.Metadata.DateRange.End, 0).UTC().Format("2006-01-02 15:04 UTC")
	var output strings.Builder
	fmt.Fprintf(&output, "Reporting organization: %s", report.Metadata.OrgName)
	if report.Metadata.Email != "" {
		fmt.Fprintf(&output, " (%s)", report.Metadata.Email)
	}
	fmt.Fprintf(&output, "\nPeriod: %s to %s\n", begin, end)
	fmt.Fprintf(&output, "Messages: %d total, %d with DKIM or SPF pass, %d rejected\n", total, passed, rejected)
	output.WriteString("Sources:\n")
	output.WriteString(strings.Join(rows, "\n"))
	return output.String()
}

func parseDomains(value string) []string {
	var domains []string
	for _, domain := range strings.Split(value, ",") {
		domain = strings.Trim(strings.ToLower(strings.TrimSpace(domain)), ".")
		if domain != "" {
			domains = append(domains, domain)
		}
	}
	return domains
}

func matchingDomain(hostname string, domains []string) string {
	hostname = strings.TrimSuffix(strings.ToLower(strings.TrimSpace(hostname)), ".")
	match := ""
	for _, domain := range domains {
		domain = strings.Trim(strings.ToLower(strings.TrimSpace(domain)), ".")
		if domain != "" && (hostname == domain || strings.HasSuffix(hostname, "."+domain)) &&
			len(domain) > len(match) {
			match = domain
		}
	}
	return match
}
