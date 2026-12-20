// Package e2e implements the E2E regression gate of arch.md section 10.
//
// The suite is one narrative: it starts a disposable Garage and the image
// under test, then follows documents through the whole pipeline - import,
// duplicate, pending, correction, validation, append-only, deletion, recovery,
// restart, dashboard routes (config metadata, enum value registration, PDF
// proxy, dry-run, full correction, selection re-run), the maintenance tools (find-lost-files,
// refile-all, and their dry-run mode), and the configurable S3 prefixes
// (custom prefixes with files at the bucket root, invalid-prefix startup
// refusal). It is a regression gate for dependency upgrades (PocketBase,
// minio-go, ledongthuc/pdf, expr, Garage), not an acceptance proof.
//
// Run it from the archivist/ directory against an already built image:
//
//	E2E_IMAGE=archivist:e2e go test ./e2e -v -count=1
//
// Without E2E_IMAGE the suite skips. E2E_KEEP=1 leaves the containers
// running for debugging. GARAGE_IMAGE overrides the Garage image.
package e2e

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/credentials"
)

const (
	appC      = "archivist-e2e-app"
	garageC   = "archivist-e2e-garage"
	network   = "archivist-e2e"
	s3Addr    = "127.0.0.1:3900"
	bucket    = "archivist-e2e"
	adminMail = "admin@example.net"
	adminPass = "e2e-password-42"
)

var (
	baseURL  string
	token    string
	s3       *minio.Client
	s3KeyID  string
	s3Secret string
	dir      string
	appImage string
)

func TestMain(m *testing.M) {
	image := os.Getenv("E2E_IMAGE")
	if image == "" {
		fmt.Println("E2E: E2E_IMAGE not set, skipping (arch.md section 10)")
		os.Exit(0)
	}
	code := 1
	appImage = image
	defer func() { os.Exit(code) }()
	cleanupDockerResources()
	if err := setup(image); err != nil {
		fmt.Println("E2E setup failed:", err)
		if out, _ := run("docker", "logs", appC); out != "" {
			fmt.Println("--- app logs ---")
			fmt.Println(out)
		}
		if os.Getenv("E2E_KEEP") != "1" {
			teardown()
		}
		return
	}
	code = m.Run()
	if code != 0 {
		if out, _ := run("docker", "logs", appC); out != "" {
			fmt.Println("--- app logs ---")
			fmt.Println(out)
		}
	}
	if os.Getenv("E2E_KEEP") == "1" {
		fmt.
			Println("E2E: E2E_KEEP=1, containers left running:", appC, garageC)
		fmt.Println("E2E: dashboard URL:", baseURL)
		return
	}
	teardown()
}

func setup(image string) error {
	var err error
	dir, err = os.MkdirTemp("", "archivist-e2e-*")
	if err != nil {
		return err
	}
	if err := startGarage(); err != nil {
		return err
	}
	return startApp(image)
}

// startGarage runs a disposable single-node Garage on a private docker
// network and bootstraps layout, bucket and key (arch.md section 10).
func startGarage() error {
	secret := make([]byte, 32)
	if _, err := rand.Read(secret); err != nil {
		return err
	}
	toml := fmt.Sprintf(`metadata_dir = "/tmp/meta"
data_dir = "/tmp/data"
replication_factor = 1
rpc_bind_addr = "[::]:3901"
rpc_public_addr = "127.0.0.1:3901"
rpc_secret = "%s"
bootstrap_peers = []
[s3_api]
s3_region = "garage"
api_bind_addr = "[::]:3900"
root_domain = ".s3.garage"
`, hex.EncodeToString(secret))
	tomlPath := filepath.Join(dir, "garage.toml")
	if err := os.WriteFile(tomlPath, []byte(toml), 0o644); err != nil {
		return err
	}
	gImage := os.Getenv("GARAGE_IMAGE")
	if gImage == "" {
		gImage = "dxflrs/garage:v2.5.0"
	}
	_, _ = run("docker", "network", "create", network) // already exists is fine
	if out, err := run("docker", "run", "-d", "--name", garageC, "--network", network,
		"-p", "127.0.0.1:3900:3900", "-v", tomlPath+":/etc/garage.toml", gImage); err != nil {
		return fmt.Errorf("garage container: %w: %s", err, strings.TrimSpace(out))
	}
	if err := retry(60*time.Second, func() error { _, err := garage("status"); return err }); err != nil {
		return fmt.Errorf("garage never became ready: %w", err)
	}
	status, _ := garage("status")
	nodeID := firstHexToken(status)
	if nodeID == "" {
		return fmt.Errorf("no node id in garage status:\n%s", status)
	}
	if _, err := garage("layout", "assign", "-z", "dc1", "-c", "1G", nodeID); err != nil {
		return err
	}
	if _, err := garage("layout", "apply", "--version", "1"); err != nil {
		return err
	}
	if _, err := garage("bucket", "create", bucket); err != nil {
		return err
	}

	keyOut, err := garage("key", "create", bucket)
	if err != nil {
		return err
	}
	s3KeyID = lineValue(keyOut, "Key ID:")
	s3Secret = lineValue(keyOut, "Secret key:")
	if s3KeyID == "" || s3Secret == "" {
		return fmt.Errorf("cannot parse garage key output:\n%s", keyOut)
	}
	if _, err := garage("bucket", "allow", "--read", "--write", bucket, "--key", bucket); err != nil {
		return err
	}
	s3c, err := minio.New(s3Addr, &minio.Options{
		Creds:  credentials.NewStaticV4(s3KeyID, s3Secret, ""),
		Secure: false,
		Region: "garage",
	})
	if err != nil {
		return err
	}
	s3 = s3c
	return nil
}

// startApp runs the image under test wired to Garage, with the cron
// disabled: the tests drive the poller through POST /api/archivist/poll.
func startApp(image string) error {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return fmt.Errorf("reserve E2E host port: %w", err)
	}
	hostPort := fmt.Sprintf("%d", listener.Addr().(*net.TCPAddr).Port)
	if err := listener.Close(); err != nil {
		return fmt.Errorf("release E2E host port: %w", err)
	}
	baseURL = "http://127.0.0.1:" + hostPort

	configDir := filepath.Join(dir, "config")
	if err := os.Mkdir(configDir, 0o777); err != nil {
		return err
	}
	if err := os.Chmod(configDir, 0o777); err != nil {
		return err
	}
	cfgPath := filepath.Join(configDir, "config.jsonc")
	if err := os.WriteFile(cfgPath, []byte(testConfig), 0o644); err != nil {
		return err
	}
	dataPath := filepath.Join(dir, "pb_data")
	if err := os.Mkdir(dataPath, 0o700); err != nil {
		return err
	}
	if err := os.Chmod(dataPath, 0o777); err != nil {
		return err
	}
	env := []string{
		"ARCHIVIST_S3_ENDPOINT=" + garageC + ":3900",
		"ARCHIVIST_S3_ACCESS_KEY=" + s3KeyID,
		"ARCHIVIST_S3_SECRET_KEY=" + s3Secret,
		"ARCHIVIST_S3_BUCKET=" + bucket,
		"ARCHIVIST_S3_REGION=garage",
		"ARCHIVIST_S3_USE_SSL=false",
		"ARCHIVIST_ADMIN_EMAIL=" + adminMail,
		"ARCHIVIST_ADMIN_PASSWORD=" + adminPass,
		"ARCHIVIST_CONFIG=/config/config.jsonc",
		// Never fires (February 31st): the timing stays deterministic.
		"ARCHIVIST_POLL_INTERVAL=0 0 31 2 *",
	}
	args := []string{"run", "-d", "--name", appC, "--network", network,
		"-p", "127.0.0.1:" + hostPort + ":8090",
		"-v", configDir + ":/config",
		"-v", dataPath + ":/pb_data",
		"-v", dataPath + ":/app/pb_data"}
	for _, e := range env {
		args = append(args, "-e", e)
	}
	args = append(args, image)
	if out, err := run("docker", args...); err != nil {
		return fmt.Errorf("app container: %w: %s", err, strings.TrimSpace(out))
	}
	if err := retry(60*time.Second, checkHealth); err != nil {
		if out, _ := run("docker", "logs", appC); out != "" {
			return fmt.Errorf("app never became healthy; logs:\n%s", out)
		}
		return err
	}
	if err := authenticate(); err != nil {
		return err
	}
	return nil
}

func authenticate() error {
	token = ""
	_, body, err := api(http.MethodPost, "/api/collections/_superusers/auth-with-password",
		map[string]any{"identity": adminMail, "password": adminPass})
	if err != nil {
		return err
	}
	tok, _ := body["token"].(string)
	if tok == "" {
		return fmt.Errorf("no superuser token in response: %v", body)
	}
	token = tok
	return nil
}

func checkHealth() error {
	return waitForApp(baseURL)
}

// waitForApp polls /api/health of an app base URL until it answers.
func waitForApp(u string) error {
	resp, err := http.Get(u + "/api/health")
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	io.Copy(io.Discard, resp.Body)
	if resp.StatusCode != 200 {
		return fmt.Errorf("health: %d", resp.StatusCode)
	}
	return nil
}

// startSideApp runs an extra app container against the same Garage with
// extra environment (typically custom prefixes), on its own config and
// pb_data volumes, and returns its base URL plus a cleanup function. The
// main app container is left alone.
func startSideApp(name string, extraEnv ...string) (string, func(), error) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return "", nil, fmt.Errorf("reserve side app host port: %w", err)
	}
	hostPort := fmt.Sprintf("%d", listener.Addr().(*net.TCPAddr).Port)
	if err := listener.Close(); err != nil {
		return "", nil, fmt.Errorf("release side app host port: %w", err)
	}
	base := "http://127.0.0.1:" + hostPort

	configDir := filepath.Join(dir, name+"-config")
	if err := os.MkdirAll(configDir, 0o777); err != nil {
		return "", nil, err
	}
	if err := os.Chmod(configDir, 0o777); err != nil {
		return "", nil, err
	}
	cfgPath := filepath.Join(configDir, "config.jsonc")
	if err := os.WriteFile(cfgPath, []byte(testConfig), 0o644); err != nil {
		return "", nil, err
	}
	dataPath := filepath.Join(dir, name+"-pb_data")
	if err := os.MkdirAll(dataPath, 0o777); err != nil {
		return "", nil, err
	}
	if err := os.Chmod(dataPath, 0o777); err != nil {
		return "", nil, err
	}
	env := []string{
		"ARCHIVIST_S3_ENDPOINT=" + garageC + ":3900",
		"ARCHIVIST_S3_ACCESS_KEY=" + s3KeyID,
		"ARCHIVIST_S3_SECRET_KEY=" + s3Secret,
		"ARCHIVIST_S3_BUCKET=" + bucket,
		"ARCHIVIST_S3_REGION=garage",
		"ARCHIVIST_S3_USE_SSL=false",
		"ARCHIVIST_ADMIN_EMAIL=" + adminMail,
		"ARCHIVIST_ADMIN_PASSWORD=" + adminPass,
		"ARCHIVIST_CONFIG=/config/config.jsonc",
		// Never fires (February 31st): the timing stays deterministic.
		"ARCHIVIST_POLL_INTERVAL=0 0 31 2 *",
	}
	env = append(env, extraEnv...)
	args := []string{"run", "-d", "--name", name, "--network", network,
		"-p", "127.0.0.1:" + hostPort + ":8090",
		"-v", configDir + ":/config",
		"-v", dataPath + ":/pb_data",
		"-v", dataPath + ":/app/pb_data"}
	for _, e := range env {
		args = append(args, "-e", e)
	}
	args = append(args, appImage)
	if out, err := run("docker", args...); err != nil {
		return "", nil, fmt.Errorf("side app container: %w: %s", err, strings.TrimSpace(out))
	}
	cleanup := func() {
		run("docker", "rm", "-f", name)
		os.RemoveAll(configDir)
		os.RemoveAll(dataPath)
	}
	return base, cleanup, nil
}

func teardown() {
	cleanupDockerResources()
	os.RemoveAll(dir)
}

func cleanupDockerResources() {
	for _, name := range []string{appC, garageC} {
		if _, err := run("docker", "rm", "-f", name); err == nil {
			fmt.Println("E2E: removed previous container", name)
		}
	}
	if _, err := run("docker", "network", "rm", network); err == nil {
		fmt.Println("E2E: removed previous network", network)
	}
}

// --- small plumbing ----------------------------------------------------

func run(name string, args ...string) (string, error) {
	cmd := exec.Command(name, args...)
	var out bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &out
	err := cmd.Run()
	return out.String(), err
}

func garage(args ...string) (string, error) {
	return run("docker", append([]string{"exec", garageC, "/garage"}, args...)...)
}

func retry(timeout time.Duration, f func() error) error {
	deadline := time.Now().Add(timeout)
	var err error
	for time.Now().Before(deadline) {
		if err = f(); err == nil {
			return nil
		}
		time.Sleep(500 * time.Millisecond)
	}
	return err
}

var hexRe = regexp.MustCompile(`^[0-9a-f]{8,}$`)

// firstHexToken extracts the node id from garage status output.
func firstHexToken(s string) string {
	for _, line := range strings.Split(s, "\n") {
		fields := strings.Fields(line)
		if len(fields) > 0 && hexRe.MatchString(fields[0]) {
			return fields[0]
		}
	}
	return ""
}

func lineValue(s, prefix string) string {
	for _, line := range strings.Split(s, "\n") {
		t := strings.TrimSpace(line)
		if strings.HasPrefix(t, prefix) {
			return strings.TrimSpace(strings.TrimPrefix(t, prefix))
		}
	}
	return ""
}

// containsAny reports whether want appears in the JSON-decoded list.
func containsAny(list []any, want string) bool {
	for _, v := range list {
		if v == want {
			return true
		}
	}
	return false
}

// --- PocketBase and S3 clients ------------------------------------------

func api(method, path string, body any) (int, map[string]any, error) {
	var req *http.Request
	var err error
	if body != nil {
		var data []byte
		data, err = json.Marshal(body)
		if err != nil {
			return 0, nil, err
		}
		req, err = http.NewRequest(method, baseURL+path, bytes.NewReader(data))
	} else {
		req, err = http.NewRequest(method, baseURL+path, nil)
	}
	if err != nil {
		return 0, nil, err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if token != "" {
		req.Header.Set("Authorization", token)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(resp.Body)
	var out map[string]any
	json.Unmarshal(data, &out)
	return resp.StatusCode, out, nil
}

func call(t *testing.T, method, path string, body any) (int, map[string]any) {
	t.Helper()
	status, out, err := api(method, path, body)
	if err != nil {
		t.Fatalf("%s %s: %v", method, path, err)
	}
	return status, out
}

// poll triggers one poll pass through the superuser-only route (US-10
// waits for size/ETag stability across two passes, so a fresh upload
// needs two calls).
func poll(t *testing.T) {
	t.Helper()
	status, out := call(t, http.MethodPost, "/api/archivist/poll", nil)
	if status != 200 {
		t.Fatalf("poll route: status %d: %v", status, out)
	}
}

func listRecords(t *testing.T, collection, filter, sort string) []map[string]any {
	t.Helper()
	q := url.Values{}
	if filter != "" {
		q.Set("filter", filter)
	}
	if sort != "" {
		q.Set("sort", sort)
	}
	q.Set("perPage", "200")
	status, out := call(t, http.MethodGet, "/api/collections/"+collection+"/records?"+q.Encode(), nil)
	if status != 200 {
		t.Fatalf("list %s: status %d: %v", collection, status, out)
	}
	items, _ := out["items"].([]any)
	recs := make([]map[string]any, 0, len(items))
	for _, it := range items {
		recs = append(recs, it.(map[string]any))
	}
	return recs
}

func oneRecord(t *testing.T, collection, filter string) map[string]any {
	t.Helper()
	recs := listRecords(t, collection, filter, "")
	if len(recs) != 1 {
		t.Fatalf("want exactly 1 record in %s for %q, got %d", collection, filter, len(recs))
	}
	return recs[0]
}

func eventsOf(t *testing.T, docID string) []map[string]any {
	t.Helper()
	return listRecords(t, "document_events", "(document='"+docID+"')", "timestamp")
}

func eventPayload(t *testing.T, rec map[string]any) map[string]any {
	t.Helper()
	var data []byte
	switch raw := rec["payload"].(type) {
	case string:
		data = []byte(raw)
	case map[string]any:
		var err error
		data, err = json.Marshal(raw)
		if err != nil {
			t.Fatalf("event payload is not JSON: %v", err)
		}
	default:
		t.Fatalf("unexpected event payload type: %T", rec["payload"])
	}
	var p map[string]any
	if err := json.Unmarshal(data, &p); err != nil {
		t.Fatalf("event payload is not JSON: %v", err)
	}
	return p
}

func eventPayloadOfType(t *testing.T, evs []map[string]any, typ string) map[string]any {
	t.Helper()
	for _, e := range evs {
		if e["event_type"] == typ {
			return eventPayload(t, e)
		}
	}
	t.Fatalf("no %s event among %d events", typ, len(evs))
	return nil
}

func pbLogs(t *testing.T) []map[string]any {
	t.Helper()
	status, out := call(t, http.MethodGet, "/api/logs?perPage=200", nil)
	if status != 200 {
		t.Fatalf("logs api: status %d: %v", status, out)
	}
	items, _ := out["items"].([]any)
	recs := make([]map[string]any, 0, len(items))
	for _, it := range items {
		recs = append(recs, it.(map[string]any))
	}
	return recs
}

func s3Exists(t *testing.T, key string) bool {
	t.Helper()
	_, err := s3.StatObject(context.Background(), bucket, key, minio.StatObjectOptions{})
	return err == nil
}

// --- in-memory test PDFs (no fixtures, no generator dependency) ----------

// makePDF builds a minimal valid single-page PDF whose page text is the
// given lines. The classification outcome is the proof that the
// extraction of the application works.
func makePDF(lines []string) []byte {
	var content strings.Builder
	content.WriteString("BT /F1 12 Tf 72 720 Td\n")
	for _, l := range lines {
		content.WriteString("(" + pdfEscape(l) + ") Tj 0 -18 Td\n")
	}
	content.WriteString("ET")
	stream := content.String() + "\n"

	var buf bytes.Buffer
	buf.WriteString("%PDF-1.4\n")
	off := func() int { return buf.Len() }
	o1 := off()
	buf.WriteString("1 0 obj\n<< /Type /Catalog /Pages 2 0 R >>\nendobj\n")
	o2 := off()
	buf.WriteString("2 0 obj\n<< /Type /Pages /Kids [3 0 R] /Count 1 >>\nendobj\n")
	o3 := off()
	buf.WriteString("3 0 obj\n<< /Type /Page /Parent 2 0 R /MediaBox [0 0 612 792] /Resources << /Font << /F1 5 0 R >> >> /Contents 4 0 R >>\nendobj\n")
	o4 := off()
	buf.WriteString(fmt.Sprintf("4 0 obj\n<< /Length %d >>\nstream\n%sendstream\nendobj\n", len(stream), stream))
	o5 := off()
	buf.WriteString("5 0 obj\n<< /Type /Font /Subtype /Type1 /BaseFont /Helvetica >>\nendobj\n")
	xref := off()
	buf.WriteString("xref\n0 6\n0000000000 65535 f \n")
	for _, o := range []int{o1, o2, o3, o4, o5} {
		buf.WriteString(fmt.Sprintf("%010d 00000 n \n", o))
	}
	buf.WriteString(fmt.Sprintf("trailer\n<< /Size 6 /Root 1 0 R >>\nstartxref\n%d\n%%%%EOF\n", xref))
	return buf.Bytes()
}

func pdfEscape(s string) string {
	return strings.NewReplacer(`\`, `\\`, `(`, `\(`, `)`, `\)`).Replace(s)
}

// putPDF uploads a generated single-page PDF and returns its sha256.
func putPDF(t *testing.T, key string, lines ...string) string {
	t.Helper()
	data := makePDF(lines)
	if _, err := s3.PutObject(context.Background(), bucket, key,
		bytes.NewReader(data), int64(len(data)),
		minio.PutObjectOptions{ContentType: "application/pdf"}); err != nil {
		t.Fatalf("PutObject %s: %v", key, err)
	}
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// --- the config.jsonc mounted into the image under test -----------------
// "~" is a stand-in for a backtick: expr string literals are backticked
// (arch.md section 5) and backticks cannot appear in Go raw strings.
var testConfigRaw = `
{
  "fields": [
	{ "name": "template", "french": "Modèle de nommage", "type": "enum" },
	{ "name": "emittingCompany", "french": "Société émettrice", "type": "text", "mandatory": true },
	{ "name": "documentType", "french": "Type de document", "type": "text", "mandatory": true },
	{ "name": "emissionDate", "french": "Date d'émission", "type": "date", "mandatory": true },
	{ "name": "bankAccount", "french": "Compte bancaire", "type": "text" },
	{ "name": "statementType", "french": "Type de relevé", "type": "enum" }
  ],
  "rules": [
    {
      "when": "pages[0] contains ~Releve de compte~",
      "set": [
        { "field": "template", "value": "bank_statement" },
        { "field": "documentType", "value": "Releve de compte" },
        { "field": "emittingCompany", "eval": "firstMatch(~BRED|Fortuneo~, pages[0])" },
        { "field": "emissionDate", "eval": "date(firstMatch(~Date : ([0-9]{2}/[0-9]{2}/[0-9]{4})~, pages[0]), ~02/01/2006~)" },
        { "field": "bankAccount", "eval": "firstMatch(~Compte ([A-Za-z]+)~, pages[0])" },
        { "field": "statementType", "value": "bank" }
      ]
    }
  ],
  "templates": {
		"bank_statement": "{emittingCompany}/{emissionDate.Format(~2006-01~)}_{documentType}_{bankAccount}.pdf",
	"default": "Divers/{documentType}.pdf"
  }
}`

var testConfig = strings.ReplaceAll(testConfigRaw, "~", "`")

// unauth makes one API call with the superuser token temporarily removed.
func unauth(t *testing.T, method, path string, body any) (int, map[string]any) {
	t.Helper()
	saved := token
	token = ""
	status, out, err := api(method, path, body)
	token = saved
	if err != nil {
		t.Fatalf("%s %s: %v", method, path, err)
	}
	return status, out
}

// addDirectRecord creates a documents record straight through the PocketBase
// API (like the recovery scenario does), with the pipeline's mandatory fields.
func addDirectRecord(t *testing.T, fileKey, sha, status string, fields map[string]any) map[string]any {
	t.Helper()
	body := map[string]any{"sha256": sha, "file_key": fileKey, "status": status}
	for k, v := range fields {
		body[k] = v
	}
	return oneCall(t, http.MethodPost, "/api/collections/documents/records", body, 200, "direct record creation")
}

// jobState polls a tools job until it leaves the running state and returns
// its final state (US-40 polling contract).
func jobState(t *testing.T, jobID string) map[string]any {
	t.Helper()
	deadline := time.Now().Add(90 * time.Second)
	for {
		out := oneCall(t, http.MethodGet, "/api/archivist/tools/jobs/"+url.PathEscape(jobID), nil, 200, "job state")
		if s, _ := out["status"].(string); s != "running" && s != "" {
			return out
		}
		if time.Now().After(deadline) {
			t.Fatalf("job %s still running after 90s: %v", jobID, out)
		}
		time.Sleep(500 * time.Millisecond)
	}
}

// oneCall performs one API call and requires the given status.
func oneCall(t *testing.T, method, path string, body any, want int, what string) map[string]any {
	t.Helper()
	status, out := call(t, method, path, body)
	if status != want {
		t.Fatalf("%s: status %d, want %d: %v", what, status, want, out)
	}
	return out
}

func TestE2E(t *testing.T) {

	// 1. Startup (US-01, US-03, US-04): the app started although Garage
	// has no versioning, the collections are queryable, the versioning
	// warning is in the PocketBase logs, and the poll route is
	// superuser-only.
	t.Run("startup: healthy, migrated, versioning warning, protected poll", func(t *testing.T) {
		for _, c := range []string{"documents", "document_events"} {
			status, out := call(t, http.MethodGet, "/api/collections/"+c+"/records?perPage=1", nil)
			if status != 200 {
				t.Fatalf("collection %s not queryable: %d %v", c, status, out)
			}
		}
		// PocketBase writes log batches with a small delay.
		var found bool
		deadline := time.Now().Add(15 * time.Second)
		for !found && time.Now().Before(deadline) {
			for _, l := range pbLogs(t) {
				if msg, _ := l["message"].(string); strings.Contains(msg, "versioning") {
					found = true
				}
			}
			if !found {
				time.Sleep(500 * time.Millisecond)
			}
		}
		if !found {
			t.Fatal("versioning warning missing from the PocketBase logs")
		}
		req, _ := http.NewRequest(http.MethodPost, baseURL+"/api/archivist/poll", nil)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusForbidden {
			t.Fatalf("poll without superuser auth: want 403, got %d", resp.StatusCode)
		}
	})

	// 2. Import (US-10 to US-17): a valid simulated statement is
	// classified, filed under files/, traced by an imported event with
	// the section-4 payload.
	t.Run("import: inbox directory marker is ignored", func(t *testing.T) {
		if _, err := s3.PutObject(context.Background(), bucket, "inbox/",
			bytes.NewReader(nil), 0, minio.PutObjectOptions{}); err != nil {
			t.Fatalf("PutObject inbox directory marker: %v", err)
		}
		poll(t)
		poll(t)
		if docs := listRecords(t, "documents", "", ""); len(docs) != 0 {
			t.Fatalf("directory marker created %d document(s)", len(docs))
		}
		if s3Exists(t, "pending/") {
			t.Fatal("directory marker was copied to pending/")
		}
	})

	t.Run("import: a valid statement is classified and filed", func(t *testing.T) {
		hash := putPDF(t, "inbox/statement-1.pdf",
			"BRED", "Releve de compte", "Date : 15/12/2025", "Compte Thomas")
		poll(t)
		poll(t) // stability across two passes (US-10)
		doc := oneRecord(t, "documents", "(sha256='"+hash+"')")
		want := "files/BRED/2025-12_Releve de compte_Thomas.pdf"
		if doc["status"] != "processed" {
			t.Fatalf("status: %v", doc["status"])
		}
		if doc["file_key"] != want {
			t.Fatalf("file_key: %v, want %v", doc["file_key"], want)
		}
		if !s3Exists(t, want) {
			t.Fatalf("object %s missing from S3", want)
		}
		if s3Exists(t, "inbox/statement-1.pdf") {
			t.Fatal("source object still in inbox/")
		}
		p := eventPayloadOfType(t, eventsOf(t, doc["id"].(string)), "imported")
		before, _ := p["before"].(map[string]any)
		after, _ := p["after"].(map[string]any)
		if before["file_key"] != "inbox/statement-1.pdf" {
			t.Fatalf("before.file_key: %v", before)
		}
		if after["file_key"] != want || after["status"] != "processed" {
			t.Fatalf("after: %v", after)
		}
		if _, has := p["errors"]; has {
			t.Fatalf("unexpected errors: %v", p["errors"])
		}
	})

	// 3. Duplicate (US-12): same content re-uploaded, deleted from
	// inbox/, no record, no event.
	t.Run("duplicate: same content is dropped, no record, no event", func(t *testing.T) {
		putPDF(t, "inbox/statement-1-copy.pdf",
			"BRED", "Releve de compte", "Date : 15/12/2025", "Compte Thomas")
		poll(t)
		poll(t)
		if s3Exists(t, "inbox/statement-1-copy.pdf") {
			t.Fatal("duplicate not deleted from inbox/")
		}
		docs := listRecords(t, "documents", "", "")
		if len(docs) != 1 {
			t.Fatalf("want 1 document, got %d", len(docs))
		}
		if evs := eventsOf(t, docs[0]["id"].(string)); len(evs) != 1 {
			t.Fatalf("a duplicate must not create events, got %d", len(evs))
		}
	})

	// 3b. Non-PDF (US-12): an object that is not a PDF is left as-is in
	// inbox/, never imported — no record, no event.
	t.Run("non-pdf: a non-PDF object is left in place, not imported", func(t *testing.T) {
		data := []byte("not a pdf at all\n")
		if _, err := s3.PutObject(context.Background(), bucket, "inbox/notes.txt",
			bytes.NewReader(data), int64(len(data)), minio.PutObjectOptions{}); err != nil {
			t.Fatalf("PutObject notes.txt: %v", err)
		}
		poll(t)
		poll(t)
		if !s3Exists(t, "inbox/notes.txt") {
			t.Fatal("non-PDF object was removed from inbox/")
		}
		if docs := listRecords(t, "documents", "(file_key='inbox/notes.txt')", ""); len(docs) != 0 {
			t.Fatalf("non-PDF object was imported: %d record(s)", len(docs))
		}
	})

	// 4. Pending (US-13 to US-15): a missing mandatory date routes the
	// document to pending/ with the causes in the imported event and the
	// recognized fields kept for the correction form.
	t.Run("pending: a missing mandatory date routes to review", func(t *testing.T) {
		hash := putPDF(t, "inbox/no-date.pdf", "BRED", "Releve de compte", "Compte Thomas")
		poll(t)
		poll(t)
		doc := oneRecord(t, "documents", "(sha256='"+hash+"')")
		if doc["status"] != "pending" {
			t.Fatalf("status: %v", doc["status"])
		}
		if doc["file_key"] != "pending/no-date.pdf" {
			t.Fatalf("file_key: %v", doc["file_key"])
		}
		p := eventPayloadOfType(t, eventsOf(t, doc["id"].(string)), "imported")
		errs, ok := p["errors"].([]any)
		if !ok || len(errs) == 0 {
			t.Fatalf("want errors in the imported event, got %v", p)
		}
		after, _ := p["after"].(map[string]any)
		if after["documentType"] != "Releve de compte" {
			t.Fatalf("recognized fields must be kept: %v", after)
		}
	})

	// 5. Correction (US-22): a field PATCH persists the values with no
	// side effect - no re-filing, no status change; the corrected event
	// carries the field diff alone.
	t.Run("correction: a field PATCH persists with no side effect", func(t *testing.T) {
		pending := listRecords(t, "documents", "(status='pending')", "")
		if len(pending) != 1 {
			t.Fatalf("want 1 pending document, got %d", len(pending))
		}
		id := pending[0]["id"].(string)
		status, out := call(t, http.MethodPatch, "/api/collections/documents/records/"+id,
			map[string]any{"emissionDate": "2026-01-15"})
		if status != 200 {
			t.Fatalf("correction refused: %d %v", status, out)
		}
		doc := oneRecord(t, "documents", "(id='"+id+"')")
		if doc["status"] != "pending" {
			t.Fatalf("status must not change on a field edit: %v", doc["status"])
		}
		if doc["file_key"] != "pending/no-date.pdf" {
			t.Fatalf("file_key must not change on a field edit: %v", doc["file_key"])
		}
		if !s3Exists(t, "pending/no-date.pdf") {
			t.Fatal("the object must stay in pending/")
		}
		if s3Exists(t, "files/BRED/2026-01_Releve de compte_Thomas.pdf") {
			t.Fatal("a field edit must not re-file the object")
		}
		p := eventPayloadOfType(t, eventsOf(t, id), "corrected")
		before, _ := p["before"].(map[string]any)
		after, _ := p["after"].(map[string]any)
		if _, has := before["emissionDate"]; has {
			t.Fatalf("emissionDate was unknown before the correction: %v", before)
		}
		if after["emissionDate"] != "2026-01-15T00:00:00Z" {
			t.Fatalf("after.emissionDate: %v", after)
		}
		for _, s := range []string{"file_key", "status"} {
			if _, has := before[s]; has {
				t.Fatalf("%s must not appear in a field-edit diff: %v", s, before)
			}
			if _, has := after[s]; has {
				t.Fatalf("%s must not appear in a field-edit diff: %v", s, after)
			}
		}
	})
	// 6. Validation (US-23): a status-only PATCH appends the validated
	// event; file_key is untouched and the snapshots carry the status
	// alone.
	t.Run("validation: a status-only PATCH appends validated", func(t *testing.T) {
		hash := putPDF(t, "inbox/statement-2.pdf",
			"BRED", "Releve de compte", "Date : 15/01/2026", "Compte Thomas")
		poll(t)
		poll(t)
		doc := oneRecord(t, "documents", "(sha256='"+hash+"')")
		if doc["status"] != "processed" {
			t.Fatalf("status: %v", doc["status"])
		}
		id := doc["id"].(string)
		oldKey := doc["file_key"].(string)
		status, out := call(t, http.MethodPatch, "/api/collections/documents/records/"+id,
			map[string]any{"status": "validated"})
		if status != 200 {
			t.Fatalf("validation refused: %d %v", status, out)
		}
		doc = oneRecord(t, "documents", "(id='"+id+"')")
		if doc["file_key"] != oldKey {
			t.Fatalf("file_key must not change: %v -> %v", oldKey, doc["file_key"])
		}
		p := eventPayloadOfType(t, eventsOf(t, id), "validated")
		before, _ := p["before"].(map[string]any)
		after, _ := p["after"].(map[string]any)
		if before["status"] != "processed" || after["status"] != "validated" {
			t.Fatalf("snapshots: %v -> %v", before, after)
		}
		if _, has := before["file_key"]; has {
			t.Fatal("validated snapshots carry the status alone")
		}

		// Back to processed (US-23): the reverse transition appends the
		// reprocessed event, still without touching file_key; pending is
		// refused on its own.
		status, out = call(t, http.MethodPatch, "/api/collections/documents/records/"+id,
			map[string]any{"status": "processed"})
		if status != 200 {
			t.Fatalf("reopening refused: %d %v", status, out)
		}
		doc = oneRecord(t, "documents", "(id='"+id+"')")
		if doc["file_key"] != oldKey {
			t.Fatalf("file_key must not change on reopening: %v -> %v", oldKey, doc["file_key"])
		}
		p = eventPayloadOfType(t, eventsOf(t, id), "reprocessed")
		before, _ = p["before"].(map[string]any)
		after, _ = p["after"].(map[string]any)
		if before["status"] != "validated" || after["status"] != "processed" {
			t.Fatalf("reprocessed snapshots: %v -> %v", before, after)
		}
		status, _ = call(t, http.MethodPatch, "/api/collections/documents/records/"+id,
			map[string]any{"status": "pending"})
		if status == 200 {
			t.Fatal("a status change to pending must be refused")
		}
	})

	// 7. Append-only (US-04): PATCH and DELETE on document_events are
	// refused, superuser included, and the count is unchanged.
	t.Run("append-only: document_events mutations are refused", func(t *testing.T) {
		evs := listRecords(t, "document_events", "", "")
		if len(evs) == 0 {
			t.Fatal("no events to protect")
		}
		id := evs[0]["id"].(string)
		if status, _ := call(t, http.MethodPatch, "/api/collections/document_events/records/"+id,
			map[string]any{"event_type": "corrected"}); status < 400 {
			t.Fatalf("PATCH on document_events must be refused, got %d", status)
		}
		if status, _ := call(t, http.MethodDelete, "/api/collections/document_events/records/"+id, nil); status < 400 {
			t.Fatalf("DELETE on document_events must be refused, got %d", status)
		}
		if n := len(listRecords(t, "document_events", "", "")); n != len(evs) {
			t.Fatalf("event count changed: %d -> %d", len(evs), n)
		}
	})

	// 8. Deletion (US-24): deleting a documents record deletes the S3
	// object; the history follows via the cascade delete.
	t.Run("deletion: a deleted record removes the S3 object", func(t *testing.T) {
		pending := listRecords(t, "documents", "(status='pending')", "")
		if len(pending) != 1 {
			t.Fatalf("want 1 pending document, got %d", len(pending))
		}
		id := pending[0]["id"].(string)
		if n := len(eventsOf(t, id)); n == 0 {
			t.Fatal("no events before deletion")
		}
		status, out := call(t, http.MethodDelete, "/api/collections/documents/records/"+id, nil)
		if status != 204 {
			t.Fatalf("delete refused: %d %v", status, out)
		}
		if s3Exists(t, "pending/no-date.pdf") {
			t.Fatal("S3 object not deleted with the record")
		}
		if n := len(eventsOf(t, id)); n != 0 {
			t.Fatal("history not cascade-deleted with the record")
		}
	})

	// 9. Recovery (US-11): a stuck record - file_key still under inbox/,
	// created directly through the API - is completed by the next pass.
	t.Run("recovery: a stuck filing is completed by the next pass", func(t *testing.T) {
		hash := putPDF(t, "inbox/stuck.pdf",
			"BRED", "Releve de compte", "Date : 01/02/2026", "Compte Thomas")
		status, out := call(t, http.MethodPost, "/api/collections/documents/records", map[string]any{
			"sha256":          hash,
			"file_key":        "inbox/stuck.pdf",
			"status":          "processed",
			"template":        "bank_statement",
			"emittingCompany": "BRED",
			"documentType":    "Releve de compte",
			"emissionDate":    "2026-02-01",
			"bankAccount":     "Thomas",
		})
		if status != 200 {
			t.Fatalf("stuck record creation: %d %v", status, out)
		}
		poll(t) // the recovery runs at the start of the pass
		want := "files/BRED/2026-02_Releve de compte_Thomas.pdf"
		doc := oneRecord(t, "documents", "(sha256='"+hash+"')")
		if doc["file_key"] != want {
			t.Fatalf("file_key: %v, want %v", doc["file_key"], want)
		}
		if !s3Exists(t, want) || s3Exists(t, "inbox/stuck.pdf") {
			t.Fatal("recovery did not complete the filing")
		}
	})

	// 10. Restart: the container restarts with all state intact.
	t.Run("restart: state survives a container restart", func(t *testing.T) {
		before := listRecords(t, "documents", "", "")
		if out, err := run("docker", "restart", appC); err != nil {
			t.Fatalf("docker restart: %v\n%s", err, out)
		}
		if err := retry(60*time.Second, checkHealth); err != nil {
			t.Fatalf("app never came back: %v", err)
		}
		if err := authenticate(); err != nil {
			t.Fatalf("superuser reauthentication after restart: %v", err)
		}
		after := listRecords(t, "documents", "", "")
		if len(after) != len(before) {
			t.Fatalf("documents lost across restart: %d -> %d", len(before), len(after))
		}
	})

	// 11. Dashboard config (US-31, US-37): the metadata route serves the
	// declared fields, the official enum vocabularies read from the
	// collection schema (the template field follows the configuration)
	// and the template names; unauthenticated requests are refused.
	t.Run("config: metadata route serves fields, enums and templates", func(t *testing.T) {
		status, out := call(t, http.MethodGet, "/api/archivist/config", nil)
		if status != 200 {
			t.Fatalf("config route: status %d: %v", status, out)
		}
		fields, _ := out["fields"].([]any)
		if len(fields) != 6 {
			t.Fatalf("want 6 declared fields, got %d", len(fields))
		}
		byName := map[string]map[string]any{}
		for _, f := range fields {
			m, _ := f.(map[string]any)
			byName[m["name"].(string)] = m
		}
		if byName["emissionDate"]["type"] != "date" || byName["emissionDate"]["mandatory"] != true {
			t.Fatalf("emissionDate metadata: %v", byName["emissionDate"])
		}
		if byName["statementType"]["type"] != "enum" {
			t.Fatalf("statementType metadata: %v", byName["statementType"])
		}
		if byName["bankAccount"]["mandatory"] != false {
			t.Fatalf("bankAccount metadata: %v", byName["bankAccount"])
		}
		enums, _ := out["enums"].(map[string]any)
		vocab, _ := enums["statementType"].([]any)
		if len(vocab) != 1 || vocab[0] != "bank" {
			t.Fatalf("statementType vocabulary: %v", enums)
		}
		tplVocab, _ := enums["template"].([]any)
		if len(tplVocab) != 2 || tplVocab[0] != "bank_statement" || tplVocab[1] != "default" {
			t.Fatalf("template vocabulary must follow the configuration: %v", enums)
		}
		templates, _ := out["templates"].([]any)
		wantTpl := map[string]bool{"bank_statement": false, "default": false}
		for _, name := range templates {
			if _, ok := wantTpl[name.(string)]; ok {
				wantTpl[name.(string)] = true
			}
		}
		for name, seen := range wantTpl {
			if !seen {
				t.Fatalf("template %s missing from %v", name, templates)
			}
		}
		blob, _ := json.Marshal(out)
		if strings.Contains(string(blob), s3Secret) {
			t.Fatal("config route leaks the S3 secret")
		}
		if status, _ := unauth(t, http.MethodGet, "/api/archivist/config", nil); status != 403 {
			t.Fatalf("config without superuser auth: want 403, got %d", status)
		}
	})

	// 12. PDF proxy (US-34): the route streams the S3 object; the browser
	// never reaches the S3 cluster.
	t.Run("pdf: the proxy streams the S3 object", func(t *testing.T) {
		doc := oneRecord(t, "documents", "(file_key='files/BRED/2025-12_Releve de compte_Thomas.pdf')")
		id := doc["id"].(string)
		req, _ := http.NewRequest(http.MethodGet, baseURL+"/api/archivist/documents/"+id+"/pdf", nil)
		req.Header.Set("Authorization", token)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		data, _ := io.ReadAll(resp.Body)
		if resp.StatusCode != 200 {
			t.Fatalf("pdf proxy: status %d", resp.StatusCode)
		}
		if ct := resp.Header.Get("Content-Type"); !strings.HasPrefix(ct, "application/pdf") {
			t.Fatalf("content type: %q", ct)
		}
		sum := sha256.Sum256(data)
		if hex.EncodeToString(sum[:]) != doc["sha256"] {
			t.Fatal("the proxied bytes differ from the stored object")
		}
		if status, _ := unauth(t, http.MethodGet, "/api/archivist/documents/"+id+"/pdf", nil); status != 403 {
			t.Fatalf("pdf without superuser auth: want 403, got %d", status)
		}
	})

	// 13. Dry-run (US-35): the two exclusive modes share one response
	// shape and persist nothing - no record, no event, no S3 object.
	t.Run("dry-run: proposals and live render, nothing persisted", func(t *testing.T) {
		doc := oneRecord(t, "documents", "(file_key='files/BRED/2026-01_Releve de compte_Thomas.pdf')")
		id := doc["id"].(string)
		path := "/api/archivist/documents/" + id + "/dry-run"
		evCount := len(eventsOf(t, id))

		// Mode A - no body: the pipeline proposal.
		status, out := call(t, http.MethodPost, path, nil)
		if status != 200 {
			t.Fatalf("dry-run proposal: %d %v", status, out)
		}
		fields, _ := out["fields"].(map[string]any)
		if fields["emittingCompany"] != "BRED" || fields["bankAccount"] != "Thomas" {
			t.Fatalf("proposed fields: %v", fields)
		}
		if fields["emissionDate"] != "2026-01-15T00:00:00Z" {
			t.Fatalf("proposed emissionDate: %v", fields["emissionDate"])
		}
		if out["template"] != "bank_statement" {
			t.Fatalf("template: %v", out["template"])
		}
		if out["rendered"] != "files/BRED/2026-01_Releve de compte_Thomas.pdf" {
			t.Fatalf("rendered: %v", out["rendered"])
		}
		if errs, _ := out["errors"].([]any); len(errs) != 0 {
			t.Fatalf("unexpected errors: %v", errs)
		}

		// US-42: the classification mode returns the rule trace - the
		// modifying rules only, in evaluation order, each with the field,
		// the final value and the producing eval expression.
		trace, _ := out["trace"].([]any)
		if len(trace) != 6 {
			t.Fatalf("classification trace: want 6 entries (one per set), got %d: %v", len(trace), out["trace"])
		}
		first, _ := trace[0].(map[string]any)
		if first["op"] != "set" || first["field"] != "template" || first["value"] != "bank_statement" || first["expr"] != nil {
			t.Fatalf("first trace entry (constant set): %v", first)
		}
		var evalEntry map[string]any
		for _, e := range trace {
			m, _ := e.(map[string]any)
			if m["field"] == "emittingCompany" {
				evalEntry = m
			}
		}
		if evalEntry == nil || evalEntry["op"] != "set" || evalEntry["value"] != "BRED" || evalEntry["expr"] == "" {
			t.Fatalf("eval trace entry: %v", evalEntry)
		}

		// Mode B - values: the merged render, same response shape; the
		// render mode carries no trace.
		status, out = call(t, http.MethodPost, path, map[string]any{"bankAccount": "Nappez"})
		if status != 200 {
			t.Fatalf("dry-run with values: %d %v", status, out)
		}
		if _, has := out["trace"]; has {
			t.Fatalf("render mode must not return a trace: %v", out["trace"])
		}
		fields, _ = out["fields"].(map[string]any)
		if fields["bankAccount"] != "Nappez" {
			t.Fatalf("merged fields: %v", fields)
		}
		if out["rendered"] != "files/BRED/2026-01_Releve de compte_Nappez.pdf" {
			t.Fatalf("rendered: %v", out["rendered"])
		}

		// Mode B - type error: per-field error, empty rendered name.
		status, out = call(t, http.MethodPost, path, map[string]any{"emissionDate": "not-a-date"})
		if status != 200 {
			t.Fatalf("dry-run type error: %d %v", status, out)
		}
		if errs, _ := out["errors"].([]any); len(errs) == 0 {
			t.Fatalf("want a per-field error, got %v", out)
		}
		if out["rendered"] != "" {
			t.Fatalf("rendered must be empty on error: %v", out["rendered"])
		}

		// Unknown fields are refused outright.
		if status, _ = call(t, http.MethodPost, path, map[string]any{"nope": "x"}); status != 400 {
			t.Fatalf("unknown field must be refused with 400, got %d", status)
		}

		// Nothing persisted.
		doc2 := oneRecord(t, "documents", "(id='"+id+"')")
		if doc2["file_key"] != doc["file_key"] || doc2["status"] != doc["status"] {
			t.Fatal("dry-run must not touch the record")
		}
		if n := len(eventsOf(t, id)); n != evCount {
			t.Fatalf("dry-run created %d event(s)", n-evCount)
		}
		if status, _ := unauth(t, http.MethodPost, path, nil); status != 403 {
			t.Fatalf("dry-run without superuser auth: want 403, got %d", status)
		}
	})

	// 14. Full correction (US-36).
	t.Run("correction: a pending document is re-filed and validated", func(t *testing.T) {
		hash := putPDF(t, "inbox/undated-2.pdf", "BRED", "Releve de compte", "Compte Thomas")
		poll(t)
		poll(t)
		doc := oneRecord(t, "documents", "(sha256='"+hash+"')")
		id := doc["id"].(string)
		if doc["status"] != "pending" {
			t.Fatalf("status: %v", doc["status"])
		}
		want := "files/BRED/2026-03_Releve de compte_Thomas.pdf"
		status, out := call(t, http.MethodPost, "/api/archivist/documents/"+id+"/correct",
			map[string]any{"emissionDate": "2026-03-10"})
		if status != 200 {
			t.Fatalf("correct refused: %d %v", status, out)
		}
		doc = oneRecord(t, "documents", "(id='"+id+"')")
		if doc["file_key"] != want {
			t.Fatalf("file_key: %v, want %v", doc["file_key"], want)
		}
		if doc["status"] != "validated" {
			t.Fatalf("status: %v", doc["status"])
		}
		if !s3Exists(t, want) {
			t.Fatalf("object %s missing from S3", want)
		}
		if s3Exists(t, "pending/undated-2.pdf") {
			t.Fatal("the pending/ object was not removed")
		}
		p := eventPayloadOfType(t, eventsOf(t, id), "corrected")
		before, _ := p["before"].(map[string]any)
		after, _ := p["after"].(map[string]any)
		if before["file_key"] != "pending/undated-2.pdf" {
			t.Fatalf("before.file_key: %v", before)
		}
		if after["file_key"] != want || after["status"] != "validated" {
			t.Fatalf("after: %v", after)
		}
		if _, has := before["emissionDate"]; has {
			t.Fatalf("emissionDate was unknown before the correction: %v", before)
		}
		if after["emissionDate"] != "2026-03-10T00:00:00Z" {
			t.Fatalf("after.emissionDate: %v", after)
		}
		if status, _ := unauth(t, http.MethodPost, "/api/archivist/documents/"+id+"/correct",
			map[string]any{"emissionDate": "2026-03-10"}); status != 403 {
			t.Fatalf("correct without superuser auth: want 403, got %d", status)
		}
	})

	t.Run("correction: a value error leaves everything unchanged", func(t *testing.T) {
		doc := oneRecord(t, "documents", "(file_key='files/BRED/2026-01_Releve de compte_Thomas.pdf')")
		id := doc["id"].(string)
		evCount := len(eventsOf(t, id))
		status, out := call(t, http.MethodPost, "/api/archivist/documents/"+id+"/correct",
			map[string]any{"emissionDate": "not-a-date"})
		if status != 400 {
			t.Fatalf("want 400, got %d %v", status, out)
		}
		doc2 := oneRecord(t, "documents", "(id='"+id+"')")
		if doc2["file_key"] != doc["file_key"] || doc2["status"] != doc["status"] {
			t.Fatal("a refused correction must leave the record unchanged")
		}
		if n := len(eventsOf(t, id)); n != evCount {
			t.Fatalf("a refused correction created %d event(s)", n-evCount)
		}
	})

	t.Run("correction: an unchanged name skips S3 and the diff drops file_key", func(t *testing.T) {
		doc := oneRecord(t, "documents", "(file_key='files/BRED/2026-01_Releve de compte_Thomas.pdf')")
		id := doc["id"].(string)
		status, out := call(t, http.MethodPost, "/api/archivist/documents/"+id+"/correct", map[string]any{})
		if status != 200 {
			t.Fatalf("correct refused: %d %v", status, out)
		}
		doc2 := oneRecord(t, "documents", "(id='"+id+"')")
		if doc2["file_key"] != doc["file_key"] {
			t.Fatalf("file_key must not change: %v -> %v", doc["file_key"], doc2["file_key"])
		}
		if strings.Contains(doc2["file_key"].(string), " (") {
			t.Fatalf("a conflict suffix was added: %v", doc2["file_key"])
		}
		p := eventPayloadOfType(t, eventsOf(t, id), "corrected")
		before, _ := p["before"].(map[string]any)
		after, _ := p["after"].(map[string]any)
		if _, has := before["file_key"]; has {
			t.Fatalf("file_key must be absent from the diff: %v", before)
		}
		if _, has := after["file_key"]; has {
			t.Fatalf("file_key must be absent from the diff: %v", after)
		}
	})

	// 15. Static dashboard (US-30): the review pages are served from
	// pb_public/ by the application itself - plain HTML/CSS/JS, nothing
	// loaded from a CDN.
	t.Run("dashboard: static pages served with no CDN", func(t *testing.T) {
		resp, err := http.Get(baseURL + "/")
		if err != nil {
			t.Fatal(err)
		}
		data, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != 200 {
			t.Fatalf("dashboard index: status %d", resp.StatusCode)
		}
		html := string(data)
		if !strings.Contains(html, "archivist-dashboard") {
			t.Fatal("the index page is not the review dashboard")
		}
		for _, marker := range []string{"src=\"http", "href=\"http", "url(http"} {
			if strings.Contains(html, marker) {
				t.Fatalf("the dashboard loads an external resource (%s)", marker)
			}
		}
		for _, asset := range []string{"/styles.css", "/common.js", "/app.js", "/detail.js", "/document.html", "/config.html", "/config-editor.js"} {
			r, err := http.Get(baseURL + asset)
			if err != nil {
				t.Fatal(err)
			}
			body, _ := io.ReadAll(r.Body)
			r.Body.Close()
			if r.StatusCode != 200 || len(body) == 0 {
				t.Fatalf("asset %s: status %d, %d bytes", asset, r.StatusCode, len(body))
			}
		}
	})

	// 16. Enum lifecycle (US-37): the dashboard add-value route extends
	// the official list, and the startup cleanup drops the values no
	// document uses anymore.
	t.Run("enums: add-value route extends the list, cleanup drops unused values", func(t *testing.T) {
		status, out := call(t, http.MethodGet, "/api/archivist/config", nil)
		if status != 200 {
			t.Fatalf("config route: status %d: %v", status, out)
		}
		enums, _ := out["enums"].(map[string]any)
		vocab, _ := enums["statementType"].([]any)
		if len(vocab) != 1 || vocab[0] != "bank" {
			t.Fatalf("statementType vocabulary before: %v", enums)
		}

		status, out = call(t, http.MethodPost, "/api/archivist/fields/statementType/values",
			map[string]any{"value": "savings"})
		if status != 200 {
			t.Fatalf("add-value route: status %d: %v", status, out)
		}
		status, out = call(t, http.MethodGet, "/api/archivist/config", nil)
		if status != 200 {
			t.Fatalf("config route: status %d: %v", status, out)
		}
		enums, _ = out["enums"].(map[string]any)
		vocab, _ = enums["statementType"].([]any)
		if len(vocab) != 2 || !containsAny(vocab, "savings") || !containsAny(vocab, "bank") {
			t.Fatalf("statementType vocabulary after add: %v", enums)
		}

		// Refusals: unknown field, empty value, reserved placeholder,
		// template field, unauthenticated.
		if status, _ = call(t, http.MethodPost, "/api/archivist/fields/nope/values",
			map[string]any{"value": "x"}); status != 404 {
			t.Fatalf("unknown field must be refused with 404, got %d", status)
		}
		if status, _ = call(t, http.MethodPost, "/api/archivist/fields/statementType/values",
			map[string]any{"value": "   "}); status != 400 {
			t.Fatalf("empty value must be refused with 400, got %d", status)
		}
		if status, _ = call(t, http.MethodPost, "/api/archivist/fields/statementType/values",
			map[string]any{"value": "-----"}); status != 400 {
			t.Fatalf("the placeholder is reserved, got %d", status)
		}
		if status, _ = call(t, http.MethodPost, "/api/archivist/fields/template/values",
			map[string]any{"value": "custom"}); status != 400 {
			t.Fatalf("the template vocabulary follows the configuration, got %d", status)
		}
		if status, _ = unauth(t, http.MethodPost, "/api/archivist/fields/statementType/values",
			map[string]any{"value": "x"}); status != 403 {
			t.Fatalf("add-value without superuser auth: want 403, got %d", status)
		}

		// Restart: the startup cleanup drops "savings" - no document uses
		// it - and keeps "bank".
		if out, err := run("docker", "restart", appC); err != nil {
			t.Fatalf("docker restart: %v\n%s", err, out)
		}
		if err := retry(60*time.Second, checkHealth); err != nil {
			t.Fatalf("app never came back: %v", err)
		}
		if err := authenticate(); err != nil {
			t.Fatalf("superuser reauthentication after restart: %v", err)
		}
		status, out = call(t, http.MethodGet, "/api/archivist/config", nil)
		if status != 200 {
			t.Fatalf("config route: status %d: %v", status, out)
		}
		enums, _ = out["enums"].(map[string]any)
		vocab, _ = enums["statementType"].([]any)
		if len(vocab) != 1 || vocab[0] != "bank" {
			t.Fatalf("cleanup must drop the unused values: %v", enums)
		}
		tplVocab, _ := enums["template"].([]any)
		if len(tplVocab) != 2 || tplVocab[0] != "bank_statement" || tplVocab[1] != "default" {
			t.Fatalf("template vocabulary must follow the configuration: %v", enums)
		}
	})

	// 17. Tools (US-40, US-41, US-43): descriptors and refusals, the
	// find-lost scan with its dry-run, then the re-filing with its dry-run.
	t.Run("tools: descriptors and refusals", func(t *testing.T) {
		status, out := call(t, http.MethodGet, "/api/archivist/tools", nil)
		if status != 200 {
			t.Fatalf("tools route: status %d: %v", status, out)
		}
		tools, _ := out["tools"].([]any)
		if len(tools) != 2 {
			t.Fatalf("want 2 tool descriptors, got %d", len(tools))
		}
		ids := []string{}
		for _, tl := range tools {
			m, _ := tl.(map[string]any)
			ids = append(ids, m["id"].(string))
		}
		sort.Strings(ids)
		if ids[0] != "find-lost-files" || ids[1] != "refile-all" {
			t.Fatalf("tool ids: %v", ids)
		}
		if status, _ = unauth(t, http.MethodGet, "/api/archivist/tools", nil); status != 403 {
			t.Fatalf("tools without superuser auth: want 403, got %d", status)
		}
		if status, _ = unauth(t, http.MethodPost, "/api/archivist/tools/find-lost-files/run", nil); status != 403 {
			t.Fatalf("run without superuser auth: want 403, got %d", status)
		}
		if status, _ = call(t, http.MethodPost, "/api/archivist/tools/nope/run", nil); status != 409 {
			t.Fatalf("unknown tool must be refused with 409, got %d", status)
		}
		if status, _ = call(t, http.MethodGet, "/api/archivist/tools/jobs/unknown", nil); status != 404 {
			t.Fatalf("unknown job must be refused with 404, got %d", status)
		}
		if status, _ = call(t, http.MethodPost, "/api/archivist/tools/jobs/unknown/cancel", nil); status != 404 {
			t.Fatalf("unknown job cancel must be refused with 404, got %d", status)
		}
	})

	t.Run("tools: find-lost scan and its dry-run", func(t *testing.T) {
		hashInPlace := putPDF(t, "files/inplace.pdf", "releve inplace")
		addDirectRecord(t, "files/inplace.pdf", hashInPlace, "processed",
			map[string]any{"template": "bank_statement", "emittingCompany": "BRED",
				"documentType": "Releve inplace", "emissionDate": "2026-06-01", "bankAccount": "Nadine"})
		hashRel := putPDF(t, "files/new/moved.pdf", "releve relocation")
		recRel := addDirectRecord(t, "files/gone/moved.pdf", hashRel, "validated",
			map[string]any{"template": "bank_statement", "emittingCompany": "BRED",
				"documentType": "Releve relocation", "emissionDate": "2026-06-02", "bankAccount": "Nadine"})
		putPDF(t, "files/stranger.pdf", "objet sans record")
		missingSHA := sha256.Sum256([]byte("archivist-e2e-missing-object"))
		addDirectRecord(t, "files/lost/moved.pdf", hex.EncodeToString(missingSHA[:]), "pending",
			map[string]any{"template": "bank_statement", "emittingCompany": "BRED",
				"documentType": "Releve lost", "emissionDate": "2026-06-03", "bankAccount": "Nadine"})

		// Dry-run first: every outcome is computed and counted, nothing is
		// written.
		status, out := call(t, http.MethodPost, "/api/archivist/tools/find-lost-files/run",
			map[string]any{"dry_run": true})
		if status != 200 {
			t.Fatalf("find-lost dry-run: status %d: %v", status, out)
		}
		job := jobState(t, out["id"].(string))
		if job["dry_run"] != true {
			t.Fatalf("dry-run flag lost in job state: %v", job)
		}
		summary, _ := job["summary"].(map[string]any)
		if summary["corrected"].(float64) < 1 || summary["moved"].(float64) < 1 || summary["missing"].(float64) < 1 {
			t.Fatalf("dry-run summary = %v, want corrected/moved/missing >= 1", summary)
		}
		if !s3Exists(t, "files/new/moved.pdf") || !s3Exists(t, "files/stranger.pdf") {
			t.Fatal("dry-run moved an object")
		}
		if s3Exists(t, "inbox/stranger.pdf") {
			t.Fatal("dry-run created the inbox move")
		}
		if got := oneRecord(t, "documents", "(id='"+recRel["id"].(string)+"')")["file_key"]; got != "files/gone/moved.pdf" {
			t.Fatalf("dry-run corrected file_key: %v", got)
		}
		missing, _ := job["missing"].([]any)
		if !containsAny(missing, "files/lost/moved.pdf") {
			t.Fatalf("dry-run missing list = %v", missing)
		}
		correctedFiles, _ := job["corrected_files"].([]any)
		if !containsAny(correctedFiles, "files/gone/moved.pdf → files/new/moved.pdf") {
			t.Fatalf("dry-run corrected list = %v", correctedFiles)
		}
		movedFiles, _ := job["moved_files"].([]any)
		if !containsAny(movedFiles, "files/stranger.pdf → inbox/stranger.pdf") {
			t.Fatalf("dry-run moved list = %v", movedFiles)
		}

		// Real run.
		status, out = call(t, http.MethodPost, "/api/archivist/tools/find-lost-files/run", nil)
		if status != 200 {
			t.Fatalf("find-lost run: status %d: %v", status, out)
		}
		job = jobState(t, out["id"].(string))
		if job["dry_run"] != false {
			t.Fatalf("real run flagged as dry-run: %v", job["dry_run"])
		}
		if !s3Exists(t, "files/new/moved.pdf") || s3Exists(t, "files/stranger.pdf") || !s3Exists(t, "inbox/stranger.pdf") {
			t.Fatal("the real scan did not perform the planned actions")
		}
		if got := oneRecord(t, "documents", "(id='"+recRel["id"].(string)+"')")["file_key"]; got != "files/new/moved.pdf" {
			t.Fatalf("file_key not corrected: %v", got)
		}
		ev := eventPayloadOfType(t, eventsOf(t, recRel["id"].(string)), "relocated")
		if after, _ := ev["after"].(map[string]any); after["file_key"] != "files/new/moved.pdf" {
			t.Fatalf("relocated payload = %v", ev)
		}
		missing, _ = job["missing"].([]any)
		if !containsAny(missing, "files/lost/moved.pdf") {
			t.Fatalf("missing list = %v", missing)
		}
		correctedFiles, _ = job["corrected_files"].([]any)
		if !containsAny(correctedFiles, "files/gone/moved.pdf → files/new/moved.pdf") {
			t.Fatalf("corrected list = %v", correctedFiles)
		}

	})

	t.Run("tools: refile-all, collision mention and its dry-run", func(t *testing.T) {
		hashOne := putPDF(t, "files/old/Refile.pdf", "releve refile un")
		recOne := addDirectRecord(t, "files/old/Refile.pdf", hashOne, "processed",
			map[string]any{"template": "bank_statement", "emittingCompany": "BRED",
				"documentType": "Refile un", "emissionDate": "2026-07-01", "bankAccount": "Nadine"})
		hashTwo := putPDF(t, "files/old/Refile2.pdf", "releve refile deux")
		recTwo := addDirectRecord(t, "files/old/Refile2.pdf", hashTwo, "processed",
			map[string]any{"template": "bank_statement", "emittingCompany": "BRED",
				"documentType": "Refile deux", "emissionDate": "2026-07-02", "bankAccount": "Nadine"})
		// The target of the second document is already occupied: the real
		// run must apply a conflict suffix, the dry-run must say so.
		occupantHash := putPDF(t, "files/BRED/2026-07_Refile deux_Nadine.pdf", "occupant")

		// Dry-run first.
		status, out := call(t, http.MethodPost, "/api/archivist/tools/refile-all/run",
			map[string]any{"dry_run": true})
		if status != 200 {
			t.Fatalf("refile-all dry-run: status %d: %v", status, out)
		}
		job := jobState(t, out["id"].(string))
		if job["dry_run"] != true {
			t.Fatalf("dry-run flag lost in job state: %v", job)
		}
		planned, _ := job["planned"].([]any)
		if !containsAny(planned, "files/old/Refile.pdf → files/BRED/2026-07_Refile un_Nadine.pdf") {
			t.Fatalf("planned moves = %v", planned)
		}
		if !containsAny(planned, "files/old/Refile2.pdf → files/BRED/2026-07_Refile deux_Nadine (1).pdf (collision : suffixe de conflit appliqué)") {
			t.Fatalf("collision not reported in planned moves: %v", planned)
		}
		// Nothing moved, nothing written.
		if !s3Exists(t, "files/old/Refile.pdf") || !s3Exists(t, "files/old/Refile2.pdf") ||
			!s3Exists(t, "files/BRED/2026-07_Refile deux_Nadine.pdf") {
			t.Fatal("dry-run moved an object")
		}
		if s3Exists(t, "files/BRED/2026-07_Refile un_Nadine.pdf") ||
			s3Exists(t, "files/BRED/2026-07_Refile deux_Nadine (1).pdf") {
			t.Fatal("dry-run performed the planned moves")
		}
		if got := oneRecord(t, "documents", "(id='"+recOne["id"].(string)+"')")["file_key"]; got != "files/old/Refile.pdf" {
			t.Fatalf("dry-run changed file_key: %v", got)
		}
		if evs := eventsOf(t, recOne["id"].(string)); len(evs) != 0 {
			t.Fatalf("no event expected from a dry-run, got %d", len(evs))
		}

		// Real run.
		status, out = call(t, http.MethodPost, "/api/archivist/tools/refile-all/run", nil)
		if status != 200 {
			t.Fatalf("refile-all run: status %d: %v", status, out)
		}
		job = jobState(t, out["id"].(string))
		if job["dry_run"] != false {
			t.Fatalf("real run flagged as dry-run: %v", job["dry_run"])
		}
		if !s3Exists(t, "files/BRED/2026-07_Refile un_Nadine.pdf") ||
			!s3Exists(t, "files/BRED/2026-07_Refile deux_Nadine (1).pdf") {
			t.Fatal("the real run did not perform the planned moves")
		}
		if s3Exists(t, "files/old/Refile.pdf") || s3Exists(t, "files/old/Refile2.pdf") {
			t.Fatal("the old objects were not removed")
		}
		occupant, err := s3.GetObject(context.Background(), bucket,
			"files/BRED/2026-07_Refile deux_Nadine.pdf", minio.GetObjectOptions{})
		if err != nil {
			t.Fatalf("the occupying object was removed: %v", err)
		}
		occupantData, err := io.ReadAll(occupant)
		occupant.Close()
		if err != nil {
			t.Fatalf("read occupying object: %v", err)
		}
		if got := sha256.Sum256(occupantData); hex.EncodeToString(got[:]) != occupantHash {
			t.Fatal("the occupying object was overwritten by the move")
		}
		if got := oneRecord(t, "documents", "(id='"+recOne["id"].(string)+"')")["file_key"]; got != "files/BRED/2026-07_Refile un_Nadine.pdf" {
			t.Fatalf("file_key not updated: %v", got)
		}
		if got := oneRecord(t, "documents", "(id='"+recTwo["id"].(string)+"')")["file_key"]; got != "files/BRED/2026-07_Refile deux_Nadine (1).pdf" {
			t.Fatalf("file_key not updated with conflict suffix: %v", got)
		}
		afterOf := func(ev map[string]any) string {
			after, _ := ev["after"].(map[string]any)
			k, _ := after["file_key"].(string)
			return k
		}
		evOne := eventPayloadOfType(t, eventsOf(t, recOne["id"].(string)), "relocated")
		if afterOf(evOne) != "files/BRED/2026-07_Refile un_Nadine.pdf" {
			t.Fatalf("relocated payload = %v", evOne)
		}
		evTwo := eventPayloadOfType(t, eventsOf(t, recTwo["id"].(string)), "relocated")
		if afterOf(evTwo) != "files/BRED/2026-07_Refile deux_Nadine (1).pdf" {
			t.Fatalf("relocated payload = %v", evTwo)
		}
	})
	// 17b. List-page re-file (US-44): the per-document re-file of the
	// refile-all tool, for one document of the dashboard selection.
	t.Run("list refile: one document, unchanged second call, pending refused", func(t *testing.T) {
		hash := putPDF(t, "files/old/Single.pdf", "releve refile single")
		rec := addDirectRecord(t, "files/old/Single.pdf", hash, "processed",
			map[string]any{"template": "bank_statement", "emittingCompany": "BRED",
				"documentType": "Single", "emissionDate": "2026-07-03", "bankAccount": "Nadine"})
		pendingHash := putPDF(t, "files/old/PendingRefile.pdf", "releve refile pending")
		pendingRec := addDirectRecord(t, "files/old/PendingRefile.pdf", pendingHash, "pending",
			map[string]any{"emittingCompany": "BRED"})

		// Unauthenticated calls are refused, like every application route.
		status, out := unauth(t, http.MethodPost, "/api/archivist/documents/"+rec["id"].(string)+"/refile", nil)
		if status != 403 {
			t.Fatalf("unauthenticated refile: status %d: %v", status, out)
		}
		// A pending document stays in the review queue (US-43).
		status, out = call(t, http.MethodPost, "/api/archivist/documents/"+pendingRec["id"].(string)+"/refile", nil)
		if status != 400 {
			t.Fatalf("pending refile: status %d: %v", status, out)
		}
		if !s3Exists(t, "files/old/PendingRefile.pdf") {
			t.Fatal("the pending object must stay in place")
		}
		if got := oneRecord(t, "documents", "(id='"+pendingRec["id"].(string)+"')")["file_key"]; got != "files/old/PendingRefile.pdf" {
			t.Fatalf("pending file_key changed: %v", got)
		}

		// The processed document moves under the active template.
		status, out = call(t, http.MethodPost, "/api/archivist/documents/"+rec["id"].(string)+"/refile", nil)
		if status != 200 {
			t.Fatalf("refile route: status %d: %v", status, out)
		}
		if out["outcome"] != "moved" || out["target"] != "files/BRED/2026-07_Single_Nadine.pdf" {
			t.Fatalf("refile response = %v", out)
		}
		if !s3Exists(t, "files/BRED/2026-07_Single_Nadine.pdf") || s3Exists(t, "files/old/Single.pdf") {
			t.Fatal("the object was not moved")
		}
		if got := oneRecord(t, "documents", "(id='"+rec["id"].(string)+"')")["file_key"]; got != "files/BRED/2026-07_Single_Nadine.pdf" {
			t.Fatalf("file_key not updated: %v", got)
		}
		ev := eventPayloadOfType(t, eventsOf(t, rec["id"].(string)), "relocated")
		after, _ := ev["after"].(map[string]any)
		if k, _ := after["file_key"].(string); k != "files/BRED/2026-07_Single_Nadine.pdf" {
			t.Fatalf("relocated payload = %v", ev)
		}

		// A document already where its name says is unchanged.
		status, out = call(t, http.MethodPost, "/api/archivist/documents/"+rec["id"].(string)+"/refile", nil)
		if status != 200 || out["outcome"] != "unchanged" {
			t.Fatalf("second refile should be unchanged: status %d: %v", status, out)
		}
	})
	// 17c. List-page re-run (US-46): the whole rule engine re-evaluated
	// against the stored pages, then the re-filing of US-44, in one button.
	t.Run("list rerun: re-classify, re-file and back to processed", func(t *testing.T) {
		hash := putPDF(t, "files/old/Rerun.pdf", "BRED", "Releve de compte", "Date : 15/07/2026", "Compte Nadine")
		rec := addDirectRecord(t, "files/old/Rerun.pdf", hash, "validated",
			map[string]any{"emittingCompany": "Inconnu", "documentType": "Wrong",
				"emissionDate": "2026-07-04", "template": "",
				"pages": []string{"BRED\nReleve de compte\nDate : 15/07/2026\nCompte Nadine"}})
		skipHash := putPDF(t, "files/old/RerunSkipped.pdf", "aucune regle ici")
		skipRec := addDirectRecord(t, "files/old/RerunSkipped.pdf", skipHash, "validated",
			map[string]any{"documentType": "Carnet",
				"pages": []string{"aucune regle ici"}})
		pendingHash := putPDF(t, "pending/PendingRerun.pdf", "BRED", "Releve de compte", "Date : 15/07/2026", "Compte Thomas")
		pendingRec := addDirectRecord(t, "pending/PendingRerun.pdf", pendingHash, "pending",
			map[string]any{"emittingCompany": "BRED",
				"pages": []string{"BRED\nReleve de compte\nDate : 15/07/2026\nCompte Thomas"}})
		skipPendingHash := putPDF(t, "pending/PendingRerunSkipped.pdf", "aucune regle ici pour le document pending")
		skipPendingRec := addDirectRecord(t, "pending/PendingRerunSkipped.pdf", skipPendingHash, "pending",
			map[string]any{"documentType": "Carnet",
				"pages": []string{"aucune regle ici pour le document pending"}})

		// Unauthenticated calls are refused, like every application route.
		status, out := unauth(t, http.MethodPost, "/api/archivist/documents/"+rec["id"].(string)+"/rerun", nil)
		if status != 403 {
			t.Fatalf("unauthenticated rerun: status %d: %v", status, out)
		}
		// Pending documents whose new classification still fails remain
		// untouched in the review queue.
		status, out = call(t, http.MethodPost, "/api/archivist/documents/"+skipPendingRec["id"].(string)+"/rerun", nil)
		if status != 200 || out["outcome"] != "skipped" || out["reason"] == "" {
			t.Fatalf("unclassifiable pending rerun: status %d: %v", status, out)
		}
		if !s3Exists(t, "pending/PendingRerunSkipped.pdf") {
			t.Fatal("a skipped pending rerun must not move the object")
		}
		skippedPendingDoc := oneRecord(t, "documents", "(id='"+skipPendingRec["id"].(string)+"')")
		if skippedPendingDoc["status"] != "pending" || skippedPendingDoc["file_key"] != "pending/PendingRerunSkipped.pdf" {
			t.Fatalf("skipped pending document changed: status %v, file_key %v", skippedPendingDoc["status"], skippedPendingDoc["file_key"])
		}
		if evs := eventsOf(t, skipPendingRec["id"].(string)); len(evs) != 0 {
			t.Fatalf("a skipped pending rerun appended %d event(s)", len(evs))
		}

		// A pending document is reclassified and moved when the current
		// rules can now classify its stored pages.
		status, out = call(t, http.MethodPost, "/api/archivist/documents/"+pendingRec["id"].(string)+"/rerun", nil)
		if status != 200 || out["outcome"] != "updated" {
			t.Fatalf("pending rerun: status %d: %v", status, out)
		}
		pendingTarget := "files/BRED/2026-07_Releve de compte_Thomas.pdf"
		if out["target"] != pendingTarget {
			t.Fatalf("pending rerun target = %v, want %s", out["target"], pendingTarget)
		}
		if !s3Exists(t, pendingTarget) || s3Exists(t, "pending/PendingRerun.pdf") {
			t.Fatal("the successfully reclassified pending object was not moved")
		}
		pendingDoc := oneRecord(t, "documents", "(id='"+pendingRec["id"].(string)+"')")
		if pendingDoc["status"] != "processed" || pendingDoc["file_key"] != pendingTarget {
			t.Fatalf("pending document after rerun = status %v, file_key %v", pendingDoc["status"], pendingDoc["file_key"])
		}
		pendingEvent := eventPayloadOfType(t, eventsOf(t, pendingRec["id"].(string)), "corrected")
		pendingBefore, _ := pendingEvent["before"].(map[string]any)
		pendingAfter, _ := pendingEvent["after"].(map[string]any)
		if pendingBefore["status"] != "pending" || pendingAfter["status"] != "processed" ||
			pendingAfter["file_key"] != pendingTarget {
			t.Fatalf("pending corrected payload = %v", pendingEvent)
		}

		// A proposal with errors leaves a classified document untouched (skipped).
		status, out = call(t, http.MethodPost, "/api/archivist/documents/"+skipRec["id"].(string)+"/rerun", nil)
		if status != 200 || out["outcome"] != "skipped" || out["reason"] == "" {
			t.Fatalf("rerun of a document the rules cannot classify: status %d: %v", status, out)
		}
		if !s3Exists(t, "files/old/RerunSkipped.pdf") {
			t.Fatal("a skipped rerun must not move the object")
		}
		if got := oneRecord(t, "documents", "(id='"+skipRec["id"].(string)+"')")["status"]; got != "validated" {
			t.Fatalf("a skipped rerun changed the status: %v", got)
		}
		if evs := eventsOf(t, skipRec["id"].(string)); len(evs) != 0 {
			t.Fatalf("a skipped rerun appended %d event(s)", len(evs))
		}

		// The working document: the proposal replaces the stale fields,
		// the status goes back to processed and the object moves.
		status, out = call(t, http.MethodPost, "/api/archivist/documents/"+rec["id"].(string)+"/rerun", nil)
		if status != 200 || out["outcome"] != "updated" {
			t.Fatalf("rerun route: status %d: %v", status, out)
		}
		if out["target"] != "files/BRED/2026-07_Releve de compte_Nadine.pdf" {
			t.Fatalf("rerun response = %v", out)
		}
		if !s3Exists(t, "files/BRED/2026-07_Releve de compte_Nadine.pdf") || s3Exists(t, "files/old/Rerun.pdf") {
			t.Fatal("the object was not moved")
		}
		doc := oneRecord(t, "documents", "(id='"+rec["id"].(string)+"')")
		if doc["file_key"] != "files/BRED/2026-07_Releve de compte_Nadine.pdf" {
			t.Fatalf("file_key not updated: %v", doc["file_key"])
		}
		if doc["status"] != "processed" {
			t.Fatalf("status after rerun = %v, want processed", doc["status"])
		}
		if doc["emittingCompany"] != "BRED" || doc["documentType"] != "Releve de compte" {
			t.Fatalf("fields not re-classified: %v %v", doc["emittingCompany"], doc["documentType"])
		}
		ev := eventPayloadOfType(t, eventsOf(t, rec["id"].(string)), "corrected")
		before, _ := ev["before"].(map[string]any)
		after, _ := ev["after"].(map[string]any)
		if before["status"] != "validated" || after["status"] != "processed" {
			t.Fatalf("corrected payload statuses = %v / %v", before["status"], after["status"])
		}
		if k, _ := after["file_key"].(string); k != "files/BRED/2026-07_Releve de compte_Nadine.pdf" {
			t.Fatalf("corrected payload file_key = %v", after["file_key"])
		}

		// A proposal identical to the stored state is unchanged.
		status, out = call(t, http.MethodPost, "/api/archivist/documents/"+rec["id"].(string)+"/rerun", nil)
		if status != 200 || out["outcome"] != "unchanged" {
			t.Fatalf("second rerun should be unchanged: status %d: %v", status, out)
		}
	})
	// 18. Configuration editor (US-50 to US-52).
	t.Run("config editor: dry-run and activate validated drafts", func(t *testing.T) {
		status, out := call(t, http.MethodGet, "/api/archivist/config/source", nil)
		if status != 200 {
			t.Fatalf("config source: status %d: %v", status, out)
		}
		source, _ := out["source"].(string)
		if source == "" {
			t.Fatal("config source route returned an empty source")
		}
		status, out = call(t, http.MethodPost, "/api/archivist/config/dry-run", map[string]any{
			"source": source,
			"pages":  []string{},
		})
		if status != 200 {
			t.Fatalf("empty config draft dry-run: status %d: %v", status, out)
		}
		if errs, _ := out["errors"].([]any); len(errs) != 0 {
			t.Fatalf("empty draft should wait for page text: %v", errs)
		}

		pages := []string{"Releve de compte\nBRED\nCompte Thomas\nDate : 15/01/2026"}
		status, out = call(t, http.MethodPost, "/api/archivist/config/dry-run", map[string]any{
			"source": source,
			"pages":  pages,
		})
		if status != 200 {
			t.Fatalf("config draft dry-run: status %d: %v", status, out)
		}
		fields, _ := out["fields"].(map[string]any)
		if fields["emittingCompany"] != "BRED" || fields["statementType"] != "bank" {
			t.Fatalf("config draft fields: %v", fields)
		}
		trace, _ := out["trace"].([]any)
		if len(trace) == 0 {
			t.Fatal("config draft dry-run returned no rule trace")
		}

		if status, _ = call(t, http.MethodPost, "/api/archivist/config/dry-run",
			map[string]any{"source": "{", "pages": pages}); status != 422 {
			t.Fatalf("invalid draft must be rejected with 422, got %d", status)
		}
		if status, _ = unauth(t, http.MethodGet, "/api/archivist/config/source", nil); status != 403 {
			t.Fatalf("config source without superuser auth: want 403, got %d", status)
		}
		if status, _ = unauth(t, http.MethodPost, "/api/archivist/config/dry-run",
			map[string]any{"source": source, "pages": pages}); status != 403 {
			t.Fatalf("config draft dry-run without superuser auth: want 403, got %d", status)
		}
		if status, _ = unauth(t, http.MethodPut, "/api/archivist/config",
			map[string]any{"source": source}); status != 403 {
			t.Fatalf("config save without superuser auth: want 403, got %d", status)
		}

		// The "impacted files" popup route: the statement when matches the
		// statements already filed, every entry carries key and status,
		// and the refusals hold (US-50).
		statementWhen := "pages[0] contains " + "`BRED`"
		status, out = call(t, http.MethodPost, "/api/archivist/config/when-match", map[string]any{
			"source": source,
			"when":   []string{statementWhen},
		})
		if status != 200 {
			t.Fatalf("when-match: status %d: %v", status, out)
		}
		matches, _ := out["documents"].([]any)
		bredFiled := false
		for _, m := range matches {
			entry, ok := m.(map[string]any)
			if !ok {
				t.Fatalf("when-match document shape: %v", m)
			}
			key, _ := entry["file_key"].(string)
			if _, has := entry["status"]; !has {
				t.Fatalf("when-match document misses its status: %v", entry)
			}
			if strings.Contains(key, "BRED") {
				bredFiled = true
			}
		}
		if !bredFiled {
			t.Fatalf("when-match found no filed BRED statement: %v", matches)
		}
		if status, _ = call(t, http.MethodPost, "/api/archivist/config/when-match",
			map[string]any{"source": "{", "when": []string{statementWhen}}); status != 422 {
			t.Fatalf("when-match with an invalid draft must be rejected with 422, got %d", status)
		}
		if status, _ = call(t, http.MethodPost, "/api/archivist/config/when-match",
			map[string]any{"source": source, "when": []string{}}); status != 422 {
			t.Fatalf("when-match with an empty chain must be rejected with 422, got %d", status)
		}
		if status, _ = unauth(t, http.MethodPost, "/api/archivist/config/when-match",
			map[string]any{"source": source, "when": []string{statementWhen}}); status != 403 {
			t.Fatalf("when-match without superuser auth: want 403, got %d", status)
		}

		updatedSource := strings.Replace(source, `"value": "bank"`, `"value": "checking"`, 1)
		if updatedSource == source {
			t.Fatal("could not find the test rule to update")
		}
		status, out = call(t, http.MethodPut, "/api/archivist/config", map[string]any{"source": updatedSource})
		if status != 200 {
			t.Fatalf("save config: status %d: %v", status, out)
		}

		doc := oneRecord(t, "documents", "(file_key='files/BRED/2026-01_Releve de compte_Thomas.pdf')")
		docID := doc["id"].(string)
		status, out = call(t, http.MethodPost, "/api/archivist/documents/"+docID+"/dry-run", nil)
		if status != 200 {
			t.Fatalf("document dry-run after config activation: status %d: %v", status, out)
		}
		activeFields, _ := out["fields"].(map[string]any)
		if activeFields["statementType"] != "checking" {
			t.Fatalf("document route did not use active config: %v", activeFields)
		}
	})

	// 19. Prefixes (US-01): a second container with custom prefixes and files
	// at the bucket root files an import without the historical files prefix;
	// a container with an invalid pending prefix refuses to start.
	t.Run("prefixes: custom prefixes files at the bucket root", func(t *testing.T) {
		side, cleanup, err := startSideApp("archivist-e2e-app-custom",
			"ARCHIVIST_S3_INBOX_PREFIX=in/",
			"ARCHIVIST_S3_PENDING_PREFIX=wait/",
			"ARCHIVIST_S3_FILES_PREFIX=/")
		if err != nil {
			t.Fatalf("side app: %v", err)
		}
		defer cleanup()
		if err := retry(60*time.Second, func() error { return waitForApp(side) }); err != nil {
			t.Fatalf("side app never became healthy: %v", err)
		}

		savedURL, savedToken := baseURL, token
		baseURL, token = side, ""
		defer func() { baseURL, token = savedURL, savedToken }()
		if err := authenticate(); err != nil {
			t.Fatalf("side app authentication: %v", err)
		}

		hash := putPDF(t, "in/custom-root.pdf",
			"BRED", "Releve de compte", "Date : 01/04/2026", "Compte Nadia")
		poll(t) // size/ETag stability
		poll(t) // the import itself
		want := "BRED/2026-04_Releve de compte_Nadia.pdf"
		doc := oneRecord(t, "documents", "(sha256='"+hash+"')")
		if doc["file_key"] != want {
			t.Fatalf("file_key = %v, want %v (files at the bucket root)", doc["file_key"], want)
		}
		if !s3Exists(t, want) || s3Exists(t, "in/custom-root.pdf") {
			t.Fatal("the object was not filed at the bucket root")
		}
	})

	t.Run("prefixes: an invalid pending prefix refuses to start", func(t *testing.T) {
		name := "archivist-e2e-app-badprefix"
		_, cleanup, err := startSideApp(name,
			"ARCHIVIST_S3_PENDING_PREFIX=/")
		if err != nil {
			t.Fatalf("side app: %v", err)
		}
		defer cleanup()

		deadline := time.Now().Add(30 * time.Second)
		logs := ""
		for {
			status, _ := run("docker", "inspect", "-f", "{{.State.Status}}", name)
			if strings.TrimSpace(status) == "exited" {
				logs, _ = run("docker", "logs", name)
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("the app neither exited nor became healthy with an invalid prefix")
			}
			time.Sleep(500 * time.Millisecond)
		}
		if !strings.Contains(logs, "ARCHIVIST_S3_PENDING_PREFIX") {
			t.Fatalf("no explicit prefix error in the startup logs:\n%s", logs)
		}
	})
}
