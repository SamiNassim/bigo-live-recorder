package bigolistener

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"bigo-live-recorder/internal/fault"
	"bigo-live-recorder/internal/network"
)

func testRoutingVisitor() RoutingVisitor {
	return RoutingVisitor{UID: 456, Cookie: []byte("visitor-ticket"), DeviceID: "guest-device"}
}

func testRoutingResponse(seq uint32, guest RoutingVisitor) *wireWriter {
	w := &wireWriter{}
	w.i32(protocolStatusOK)
	w.u32(seq)
	w.i32(protocolAppID)
	w.string(guest.DeviceID)
	w.i64(0)
	w.u32(guest.UID)
	w.string("replacement-visitor-ticket")
	return w
}

func addTestRoute(w *wireWriter, ip string, ports ...uint16) {
	w.string(ip)
	w.i32(1)
	w.u32(uint32(len(ports)))
	for _, port := range ports {
		w.u16(port)
	}
}

func TestVisitorRouteExchange(t *testing.T) {
	t.Parallel()
	_, client, server := queryTestConnection(t)
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	guest := testRoutingVisitor()
	done := make(chan error, 1)
	go func() {
		defer server.Close()
		frame, err := server.readFrame(ctx)
		if err != nil {
			done <- err
			return
		}
		r := &wireReader{data: frame.Body}
		uid, _ := r.i32()
		seq, _ := r.i32()
		app, _ := r.i32()
		signature, _ := r.string()
		device, _ := r.string()
		ticket, _ := r.string()
		if frame.URI != uriVisitorLoginLBS || uint32(uid) != guest.UID || seq == 0 || app != protocolAppID ||
			signature != "video.live.visitor.android" || device != guest.DeviceID || ticket != string(guest.Cookie) ||
			string(r.data[r.off:]) != strings.Repeat("\x00", 20) {
			done <- errors.New("incorrect visitor request")
			return
		}
		w := testRoutingResponse(uint32(seq), guest)
		w.i32(3)
		addTestRoute(w, "192.0.2.1", 50000, 8000)
		addTestRoute(w, "2001:db8::1", 50000)
		addTestRoute(w, "198.51.100.1", 50000, 8001)
		w.i32(1) // Data after the TCP list must not become a login destination.
		addTestRoute(w, "203.0.113.99", 9999)
		done <- server.sendFrame(uriVisitorLoginLBSRes, w.Bytes())
	}()
	got, err := client.requestLinkdRoutes(ctx, guest)
	if serverErr := <-done; serverErr != nil {
		t.Fatal(serverErr)
	}
	want := []string{"192.0.2.1:50000", "[2001:db8::1]:50000", "198.51.100.1:50000", "192.0.2.1:8000", "198.51.100.1:8001"}
	if err != nil || !slices.Equal(got, want) {
		t.Fatal(got, err)
	}
	if client.session.UID != validTestSession().UID || string(client.session.Cookie) != "ticket" {
		t.Fatal("visitor replaced the authenticated account")
	}
}

func TestRouteResponseValidation(t *testing.T) {
	t.Parallel()
	guest := testRoutingVisitor()
	w := testRoutingResponse(42, guest)
	w.i32(1)
	addTestRoute(w, "192.0.2.1", 40000)
	for i := 0; i < w.Len(); i++ {
		if _, err := decodeLinkdRoutes(w.Bytes()[:i], 42, guest); err == nil {
			t.Fatalf("accepted truncated response at %d", i)
		}
	}
	for _, test := range []struct {
		seq     uint32
		visitor RoutingVisitor
	}{
		{43, guest},
		{42, RoutingVisitor{UID: 789, DeviceID: guest.DeviceID}},
		{42, RoutingVisitor{UID: guest.UID, DeviceID: "other-device"}},
	} {
		if _, err := decodeLinkdRoutes(w.Bytes(), test.seq, test.visitor); err == nil {
			t.Fatal("accepted mismatched response")
		}
	}
	for _, count := range []int32{-1, 0, 100000} {
		w := testRoutingResponse(42, guest)
		w.i32(count)
		if _, err := decodeLinkdRoutes(w.Bytes(), 42, guest); err == nil {
			t.Fatal("accepted invalid count", count)
		}
	}
	for _, host := range []string{"", "example.com", "127.0.0.1", "10.0.0.1", "169.254.169.254", "::1", "::ffff:192.168.1.1", "fe80::1", "ff02::1"} {
		w := testRoutingResponse(42, guest)
		w.i32(2)
		addTestRoute(w, host, 5000)
		addTestRoute(w, "192.0.2.1", 0)
		if _, err := decodeLinkdRoutes(w.Bytes(), 42, guest); err == nil {
			t.Fatal("accepted non-public or unusable route", host)
		}
	}
}

func TestLinkdUsesCurrentRoutesBeforeFallback(t *testing.T) {
	t.Parallel()
	s := validTestSession()
	web, fresh := "notify.example:1234", "192.0.2.5:4567"
	s.LinkdAddresses = LinkdAddresses([]string{web}, web, fresh, fresh)
	if !slices.Equal(s.LinkdAddresses, append([]string{web, fresh}, LinkdAddresses(nil)...)) {
		t.Fatal("wrong route order", s.LinkdAddresses)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	var attempts []string
	_, addr, err := dialLinkd(ctx, s, func(attempt context.Context, address string, session Session) (*linkdClient, error) {
		attempts = append(attempts, address)
		if address == web {
			if deadline, ok := attempt.Deadline(); !ok || time.Until(deadline) > 5*time.Second {
				t.Fatal("first address can exhaust the deadline")
			}
			return nil, context.DeadlineExceeded
		}
		return &linkdClient{}, nil
	})
	if err != nil || addr != fresh || !slices.Equal(attempts, []string{web, fresh}) {
		t.Fatal(attempts, addr, err)
	}
}

func TestRouteServiceFailureKeepsProxyAndOriginalRoutes(t *testing.T) {
	t.Parallel()
	requests := make(chan string, 8)
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests <- r.Method + " " + r.Host
		w.WriteHeader(http.StatusBadGateway)
	}))
	defer proxy.Close()
	route, err := network.New(network.Config{Enabled: true, URL: proxy.URL})
	if err != nil {
		t.Fatal(err)
	}
	defer route.CloseIdleConnections()
	s := validTestSession()
	s.Visitor = testRoutingVisitor()
	_, _, err = connectLinkd(network.WithRoute(t.Context(), route), s)
	if err == nil || !strings.Contains(fault.Details(err), "BIGO route lookup") {
		t.Fatal("missing discovery failure", err)
	}
	want := []string{"CONNECT newlbs.live.bigo.sg:14061", "CONNECT newlbs.live.bigo.sg:15061"}
	for _, address := range LinkdAddresses(s.LinkdAddresses) {
		want = append(want, fmt.Sprintf("CONNECT %s", address))
	}
	var got []string
	for len(requests) > 0 {
		got = append(got, <-requests)
	}
	if !slices.Equal(got, want) {
		t.Fatalf("requests=%v, want %v", got, want)
	}
}
