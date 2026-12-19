package winnet_test

import (
	"net"
	"net/http"
	"testing"

	"netsplit/internal/winnet"
)

func TestParseAdbDevices(t *testing.T) {
	sample := "* daemon not running; starting now at tcp:5037\n" +
		"* daemon started successfully\n" +
		"List of devices attached\n" +
		"PHONE0001\tdevice\n" +
		"ABCD1234\tunauthorized\n" +
		"OFFLINE99\toffline\n\n"

	online, unauth := winnet.ParseAdbDevices(sample)
	if len(online) != 1 || online[0] != "PHONE0001" {
		t.Fatalf("unexpected online devices: %+v", online)
	}
	if unauth != 1 {
		t.Fatalf("expected unauthorized=1, got %d", unauth)
	}
}

func TestHasAdbForward(t *testing.T) {
	list := "PHONE0001 tcp:7890 tcp:7890\n" +
		"OTHERDEV tcp:1080 tcp:1081\n"

	if !winnet.HasAdbForward(list, "PHONE0001", 7890, 7890) {
		t.Fatal("expected match for PHONE0001 7890->7890")
	}
	if winnet.HasAdbForward(list, "PHONE0001", 7890, 7891) {
		t.Fatal("did not expect match for mismatched remote port")
	}
	if winnet.HasAdbForward(list, "OTHERDEV", 7890, 7890) {
		t.Fatal("did not expect match for different device")
	}
	if !winnet.HasAdbForward(list, "", 1080, 1081) {
		t.Fatal("expected wildcard device match for 1080->1081")
	}
}

func TestProbeClash(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Host != "www.gstatic.com" {
			http.Error(w, "unexpected probe", http.StatusBadGateway)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})}
	go srv.Serve(ln)
	defer srv.Close()

	port := ln.Addr().(*net.TCPAddr).Port
	if err := winnet.ProbeClash(port); err != nil {
		t.Fatalf("ProbeClash: %v", err)
	}

	closed, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	deadPort := closed.Addr().(*net.TCPAddr).Port
	closed.Close()
	if err := winnet.ProbeClash(deadPort); err == nil {
		t.Fatal("expected probe failure when nothing listens")
	}
}
