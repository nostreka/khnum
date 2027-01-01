package main

import (
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"testing"
)

func TestServiceRole(t *testing.T) {
	parse := func(params string) ([]declaredRole, error) {
		return readDeclaration(strings.NewReader(declarationSample+"      etcd: {"+params+"}\n"), builtInResources)
	}
	roles, err := parse("port: 2379")
	if err != nil {
		t.Fatal(err)
	}
	r := roles[2]
	s := services[r.name]
	if r.client.String() != "127.0.0.1:2379" || strings.Count(s.config(r.client), "http://127.0.0.1:2379") != 2 {
		t.Fatal(r)
	}
	if pkg, ok := r.packagedUnit("etcd.service"); !ok || pkg != "package etcd-server" {
		t.Fatal(pkg)
	}
	for _, bad := range []string{"port: 0", "port: 65536", "port: 010", "port: 2380", "port: 2019", "port: 9000", "port: 8080", "port: '2379'", "port: 2379, file: /tmp/x", "port: 2379, command: restart"} {
		if _, err := parse(bad); err == nil {
			t.Errorf("accepted %s", bad)
		}
	}
}

func TestServiceListener(t *testing.T) {
	s := services["etcd"]
	const client = "LISTEN 0 128 127.0.0.1:2379 0.0.0.0:* users:((\"etcd\",pid=42,fd=5))\n"
	peer := strings.Replace(client, ":2379", ":2380", 1)
	other := strings.Replace(client, "pid=42", "pid=420", 1)
	if got := s.clientAddress("42", peer+other+client); got != "127.0.0.1:2379" {
		t.Fatal(got)
	}
	for _, bad := range []string{peer + other, client + strings.Replace(client, "2379", "3000", 1), strings.Replace(client, "127.0.0.1", "0.0.0.0", 1)} {
		if got := s.clientAddress("42", bad); got != "" {
			t.Fatal(got)
		}
	}
}

func TestServiceConfig(t *testing.T) {
	s := services["etcd"]
	standard := s.config(netip.MustParseAddrPort("127.0.0.1:2379"))
	if !s.compatible("# default\n\n") || !s.compatible(standard) || s.compatible(standard+"ETCD_DATA_DIR=/srv/other\n") || s.compatible("ETCD_NAME=other\n") {
		t.Fatal("unexpected adoption rules")
	}
}

func TestServiceHealth(t *testing.T) {
	for _, test := range []struct {
		status int
		body   string
		ok     bool
	}{
		{200, `{"health":"true"}`, true}, {200, `{"health":"false"}`, false}, {503, `{"health":"true"}`, false}, {200, `{"health":"true"}garbage`, false},
	} {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/health" || r.Method != "GET" {
				t.Error(r.URL, r.Method)
			}
			w.WriteHeader(test.status)
			w.Write([]byte(test.body))
		}))
		var p machinePlan
		p.serviceHealth(services["etcd"], netip.MustParseAddrPort(server.Listener.Addr().String()))
		server.Close()
		if (len(p.Evidence) == 1) != test.ok || (len(p.Missing)+len(p.Problems) == 0) != test.ok {
			t.Fatal(test, p)
		}
	}
}
