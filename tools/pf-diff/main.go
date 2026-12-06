// pf-diff compares HTTP JSON responses between a legacy backend (Node/Java/PHP/Python)
// and a migrated PlatFarm Go service across any list of endpoints, enforcing strict JSON
// type equality and reporting side-by-side latency.
//
// Example:
//
//	go run ./tools/pf-diff --legacy http://localhost:3002 --platfarm http://localhost:18000 \
//	  --prefix-from /api --prefix-to /api/my-svc \
//	  --paths "/api/items,/api/games" --header "Authorization: Bearer <jwt>"
package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"
)

type Endpoint struct {
	Method  string            `json:"method"`
	Path    string            `json:"path"`
	Body    string            `json:"body,omitempty"`
	Headers map[string]string `json:"headers,omitempty"`
}

type Result struct {
	Method         string `json:"method"`
	Path           string `json:"path"`
	LegacyStatus   int    `json:"legacyStatus"`
	PlatFarmStatus int    `json:"platfarmStatus"`
	LegacyMs       int64  `json:"legacyMs"`
	PlatFarmMs     int64  `json:"platfarmMs"`
	Pass           bool   `json:"pass"`
	Error          string `json:"error,omitempty"`
	Diffs          []Diff `json:"diffs,omitempty"`
}

type multiHeader []string

func (m *multiHeader) String() string { return strings.Join(*m, "; ") }
func (m *multiHeader) Set(v string) error {
	*m = append(*m, v)
	return nil
}

func doReq(client *http.Client, baseURL, path string, ep Endpoint, globalHeaders map[string]string) (int, []byte, int64, error) {
	fullURL := strings.TrimRight(baseURL, "/") + path
	var body io.Reader
	if ep.Body != "" {
		body = strings.NewReader(ep.Body)
	}
	method := ep.Method
	if method == "" {
		method = http.MethodGet
	}
	req, err := http.NewRequest(method, fullURL, body)
	if err != nil {
		return 0, nil, 0, err
	}
	if ep.Body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	for k, v := range globalHeaders {
		req.Header.Set(k, v)
	}
	for k, v := range ep.Headers {
		req.Header.Set(k, v)
	}
	start := time.Now()
	resp, err := client.Do(req)
	elapsed := time.Since(start).Milliseconds()
	if err != nil {
		return 0, nil, elapsed, err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	return resp.StatusCode, data, elapsed, err
}

func remapPath(path, fromPrefix, toPrefix string) string {
	if fromPrefix == "" || toPrefix == "" {
		return path
	}
	if strings.HasPrefix(path, fromPrefix) {
		return toPrefix + strings.TrimPrefix(path, fromPrefix)
	}
	return path
}

func main() {
	legacyURL := flag.String("legacy", "http://127.0.0.1:3000", "Legacy backend base URL")
	pfURL := flag.String("platfarm", "http://127.0.0.1:18000", "PlatFarm Go service or gateway base URL")
	pathsCSV := flag.String("paths", "", "Comma-separated GET paths to compare (e.g. /api/items,/api/users)")
	suiteFile := flag.String("suite-file", "", "Optional JSON file containing []Endpoint definitions")
	prefixFrom := flag.String("prefix-from", "", "Optional path prefix to replace on PlatFarm URL (e.g. /api)")
	prefixTo := flag.String("prefix-to", "", "Replacement prefix on PlatFarm URL (e.g. /api/my-svc)")
	ignoreKeys := flag.String("ignore", "timestamp,requestId,accessToken", "Comma-separated JSON keys to ignore")
	eps := flag.Float64("float-eps", 1e-9, "Numeric equality epsilon")
	timeout := flag.Duration("timeout", 15*time.Second, "Per-request HTTP timeout")
	outFile := flag.String("out", "", "Optional path to write full JSON diff report")
	var rawHeaders multiHeader
	flag.Var(&rawHeaders, "header", `Global request header "Key: Value" (repeatable)`)
	flag.Parse()

	headers := map[string]string{}
	for _, h := range rawHeaders {
		if k, v, ok := strings.Cut(h, ":"); ok {
			headers[strings.TrimSpace(k)] = strings.TrimSpace(v)
		}
	}

	var endpoints []Endpoint
	if *suiteFile != "" {
		raw, err := os.ReadFile(*suiteFile)
		if err != nil {
			fmt.Fprintf(os.Stderr, "read suite-file: %v\n", err)
			os.Exit(2)
		}
		if err := json.Unmarshal(raw, &endpoints); err != nil {
			fmt.Fprintf(os.Stderr, "parse suite-file: %v\n", err)
			os.Exit(2)
		}
	}
	for _, p := range strings.Split(*pathsCSV, ",") {
		if p = strings.TrimSpace(p); p != "" {
			endpoints = append(endpoints, Endpoint{Method: http.MethodGet, Path: p})
		}
	}
	if len(endpoints) == 0 {
		fmt.Fprintln(os.Stderr, "pf-diff: specify --paths or --suite-file")
		flag.Usage()
		os.Exit(2)
	}

	ignore := map[string]bool{}
	for _, k := range strings.Split(*ignoreKeys, ",") {
		if k = strings.TrimSpace(k); k != "" {
			ignore[k] = true
		}
	}

	client := &http.Client{Timeout: *timeout}
	results := make([]Result, 0, len(endpoints))
	passed, failed := 0, 0

	for _, ep := range endpoints {
		method := ep.Method
		if method == "" {
			method = http.MethodGet
		}
		pfPath := remapPath(ep.Path, *prefixFrom, *prefixTo)
		lStatus, lBody, lMs, lErr := doReq(client, *legacyURL, ep.Path, ep, headers)
		pStatus, pBody, pMs, pErr := doReq(client, *pfURL, pfPath, ep, headers)

		r := Result{
			Method:         method,
			Path:           ep.Path,
			LegacyStatus:   lStatus,
			PlatFarmStatus: pStatus,
			LegacyMs:       lMs,
			PlatFarmMs:     pMs,
		}
		if lErr != nil || pErr != nil {
			r.Error = fmt.Sprintf("legacy=%v platfarm=%v", lErr, pErr)
			failed++
			fmt.Printf("ERR  %s %s: %s\n", method, ep.Path, r.Error)
			results = append(results, r)
			continue
		}
		if lStatus != pStatus {
			r.Diffs = append(r.Diffs, Diff{Path: "$status", Kind: "status", Legacy: lStatus, PlatFarm: pStatus})
		}
		var lVal, pVal any
		lJErr := json.Unmarshal(lBody, &lVal)
		pJErr := json.Unmarshal(pBody, &pVal)
		if lJErr != nil || pJErr != nil {
			if string(lBody) != string(pBody) {
				r.Diffs = append(r.Diffs, Diff{Path: "$raw", Kind: "value_mismatch", Legacy: string(lBody), PlatFarm: string(pBody)})
			}
		} else {
			r.Diffs = append(r.Diffs, Compare("$", lVal, pVal, ignore, *eps)...)
		}

		if len(r.Diffs) == 0 {
			r.Pass = true
			passed++
			fmt.Printf("PASS [%d] %s %s (legacy %dms / platfarm %dms)\n", lStatus, method, ep.Path, lMs, pMs)
		} else {
			failed++
			fmt.Printf("FAIL [legacy=%d platfarm=%d] %s %s (%d diffs)\n", lStatus, pStatus, method, ep.Path, len(r.Diffs))
			for i, d := range r.Diffs {
				if i >= 5 {
					fmt.Printf("  ... +%d more diffs\n", len(r.Diffs)-5)
					break
				}
				fmt.Printf("  - %s (%s): legacy=%v platfarm=%v\n", d.Path, d.Kind, d.Legacy, d.PlatFarm)
			}
		}
		results = append(results, r)
	}

	fmt.Printf("\nSummary: %d passed, %d failed (total %d)\n", passed, failed, len(results))
	if *outFile != "" {
		raw, _ := json.MarshalIndent(results, "", "  ")
		_ = os.WriteFile(*outFile, raw, 0o644)
	}
	if failed > 0 {
		os.Exit(1)
	}
}
