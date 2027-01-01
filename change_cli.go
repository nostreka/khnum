package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"time"
)

const changeUsage = `Usage:
  khnum change show [-server URL] [-token-file PATH]
  khnum change plan [-server URL] [-token-file PATH] EDIT.json
  khnum change propose [-server URL] [-token-file PATH] -preview REVISION EDIT.json
  khnum change result [-server URL] [-token-file PATH] REVISION
  khnum change events [-server URL] [-token-file PATH] [-after POSITION]`

// runChange prints the answers of the API as they are.
func runChange(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	usage := func() int { fmt.Fprintln(stderr, changeUsage); return 2 }
	if len(args) == 0 {
		return usage()
	}
	flags := flag.NewFlagSet("change", flag.ContinueOnError)
	flags.SetOutput(stderr)
	flags.Usage = func() { usage() }
	server := flags.String("server", "http://127.0.0.1:8090", "panel address")
	tokenFile := flags.String("token-file", "", "token file (defaults to KHNUM_TOKEN)")
	preview := flags.String("preview", "", "revision returned by plan")
	after := flags.Int64("after", 0, "next from the previous answer")
	if flags.Parse(args[1:]) != nil {
		return 2
	}
	argument := flags.Arg(0)
	want := 1
	if args[0] == "show" || args[0] == "events" {
		want = 0
	}
	if flags.NArg() != want || (args[0] == "propose") != (*preview != "") {
		return usage()
	}

	method, path := http.MethodGet, "/api/declaration"
	var body []byte
	var err error
	switch args[0] {
	case "show":
	case "events":
		path = "/api/events?after=" + strconv.FormatInt(*after, 10)
	case "result":
		path = changePath + url.PathEscape(argument)
	case "plan", "propose":
		method = http.MethodPost
		body, err = readEdit(argument, stdin, *preview)
	default:
		return usage()
	}
	if err == nil {
		err = callPanel(*server, *tokenFile, method, path, body, stdout)
	}
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 2
	}
	return 0
}

func readEdit(name string, stdin io.Reader, preview string) ([]byte, error) {
	if name != "-" {
		f, err := os.Open(name)
		if err != nil {
			return nil, err
		}
		defer f.Close()
		stdin = f
	}
	var edit declarationEdit
	dec := json.NewDecoder(stdin)
	dec.DisallowUnknownFields()
	if err := dec.Decode(&edit); err != nil {
		return nil, fmt.Errorf("edit: %w", err)
	}
	if edit.SaveOn != "" || edit.Review {
		return nil, errors.New("edit: leave out save_on and review, khnum change propose sets them")
	}
	edit.SaveOn, edit.Review = preview, preview != ""
	return json.Marshal(edit)
}

func callPanel(server, tokenFile, method, path string, body []byte, out io.Writer) error {
	base, err := validateServerURL(server)
	if err != nil {
		return err
	}
	token, err := loadCLIToken(tokenFile)
	if err != nil {
		return err
	}
	req, err := http.NewRequest(method, base+path, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	client := &http.Client{Timeout: time.Minute, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		// A conflict names the fields, so show the whole answer.
		text, _ := io.ReadAll(io.LimitReader(resp.Body, maxBody))
		return fmt.Errorf("server returned HTTP %d: %s", resp.StatusCode, bytes.TrimSpace(text))
	}
	_, err = io.Copy(out, resp.Body)
	return err
}
