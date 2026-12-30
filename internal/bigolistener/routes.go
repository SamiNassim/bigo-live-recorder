package bigolistener

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"time"

	"bigo-live-recorder/internal/fault"
)

const (
	uriVisitorLoginLBS    = 1101313
	uriVisitorLoginLBSRes = 1101569
)

// RoutingVisitor is the temporary guest issued alongside the account ticket.
// It is used only for BIGO's LBS route lookup.
type RoutingVisitor struct {
	UID      uint32
	Cookie   []byte
	DeviceID string
}

func connectLinkd(ctx context.Context, session Session) (hubClient, string, error) {
	var routes []string
	var lookupErr error
	if session.Visitor.UID != 0 {
		routes, lookupErr = lookupLinkd(ctx, session.Visitor)
		session.Visitor = RoutingVisitor{}
	}
	session.LinkdAddresses = LinkdAddresses(session.LinkdAddresses, routes...)
	client, address, err := dialLinkd(ctx, session, dialOneLinkd)
	if err != nil {
		if lookupErr != nil {
			err = fault.WithDetails(err, "BIGO route lookup: "+lookupErr.Error())
		}
		return nil, "", err
	}
	return client, address, err
}

func lookupLinkd(ctx context.Context, visitor RoutingVisitor) ([]string, error) {
	// Bound discovery separately so the original routes remain usable if
	// the network or configured proxy blocks LBS.
	var routes []string
	var err error
	for _, address := range []string{"newlbs.live.bigo.sg:14061", "newlbs.live.bigo.sg:15061"} {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		attempt, cancel := context.WithTimeout(ctx, 4*time.Second)
		var client *linkdClient
		client, err = dialNative(attempt, address, func(c *linkdClient) error {
			var lookupErr error
			routes, lookupErr = c.requestLinkdRoutes(attempt, visitor)
			return lookupErr
		})
		cancel()
		if err == nil {
			client.Close()
			return routes, nil
		}
	}
	return nil, err
}

func (c *linkdClient) requestLinkdRoutes(ctx context.Context, visitor RoutingVisitor) ([]string, error) {
	seq := c.nextSequence()
	w := &wireWriter{}
	w.u32(visitor.UID)
	w.u32(seq)
	w.i32(protocolAppID)
	w.string("video.live.visitor.android")
	w.string(visitor.DeviceID)
	w.blob(visitor.Cookie)
	w.i16(0) // No cached default or backup route versions.
	w.i16(0)
	w.i32(0) // Let BIGO locate the connection by its source address.
	w.i16(0)
	w.i32(0)
	w.string("")
	w.string("")
	w.string("")
	if err := c.sendFrameContext(ctx, uriVisitorLoginLBS, w.Bytes()); err != nil {
		return nil, err
	}
	frame, err := c.readFrame(ctx)
	if err != nil {
		return nil, err
	}
	if frame.URI != uriVisitorLoginLBSRes || frame.Status != protocolStatusOK {
		return nil, fmt.Errorf("unexpected BIGO route response uri=%d status=%d", frame.URI, frame.Status)
	}
	return decodeLinkdRoutes(frame.Body, seq, visitor)
}

func decodeLinkdRoutes(body []byte, seq uint32, visitor RoutingVisitor) ([]string, error) {
	r := &wireReader{data: body}
	result, err := r.i32()
	if err != nil {
		return nil, err
	}
	if result != protocolStatusOK {
		return nil, fmt.Errorf("BIGO route lookup returned %d", result)
	}
	responseSeq, err := r.i32()
	if err != nil || uint32(responseSeq) != seq {
		return nil, errors.New("BIGO route response has the wrong sequence")
	}
	app, err := r.i32()
	if err != nil || app != protocolAppID {
		return nil, errors.New("BIGO route response has the wrong application")
	}
	device, err := r.string()
	if err != nil || device != visitor.DeviceID {
		return nil, errors.New("BIGO route response does not match the request")
	}
	if _, err := r.take(8); err != nil { // Timestamp and client IP.
		return nil, err
	}
	uid, err := r.i32()
	if err != nil || uint32(uid) != visitor.UID {
		return nil, errors.New("BIGO route response does not match the visitor")
	}
	if _, err := r.blob(); err != nil { // Discard the refreshed visitor ticket.
		return nil, err
	}

	// Only the first list contains TCP Linkd endpoints. Ignore backup LBS
	// settings and UDP routes that follow it.
	count, err := r.i32()
	if err != nil || count < 0 || count > 32 {
		return nil, errors.New("invalid BIGO route count")
	}
	var byPort [16][]string
	for range count {
		host, err := r.string()
		if err != nil {
			return nil, err
		}
		if _, err := r.i32(); err != nil { // Group ID.
			return nil, err
		}
		n, err := r.i32()
		if err != nil || n < 0 || n > int32(len(byPort)) {
			return nil, errors.New("invalid BIGO route port count")
		}
		ip, _ := netip.ParseAddr(host)
		ip = ip.Unmap()
		for j := range n {
			port, err := r.u16()
			if err != nil {
				return nil, err
			}
			if port == 0 || !ip.IsGlobalUnicast() || ip.IsPrivate() || ip.Zone() != "" {
				continue
			}
			byPort[j] = append(byPort[j], netip.AddrPortFrom(ip, port).String())
		}
	}
	// Try distinct hosts before retrying alternate ports on the same host.
	var routes []string
	for _, addresses := range byPort {
		routes = append(routes, addresses...)
	}
	if len(routes) == 0 {
		return nil, errors.New("BIGO returned no usable TCP notification routes")
	}
	return routes, nil
}
