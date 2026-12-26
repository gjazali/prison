package egress

import (
	"errors"
	"fmt"
	"log"
	"net"
	"net/netip"
	"sync"

	"golang.org/x/net/dns/dnsmessage"

	"prison/internal/broker/protocol"
)

const (
	resolverAddress         = "127.0.0.53"
	resolverPort            = 53
	sentinelTTL             = 60
	maximumQueryBytes       = 4096
	maximumReportedRefusals = 1024
)

// resolver is the DNS server of the box. It returns a sentinel address for
// an allowed name and NXDOMAIN for other names.
type resolver struct {
	sentinels *sentinelAllocator
	allowList *allowListHolder
	logger    *log.Logger

	refusalMutex sync.Mutex
	reported     map[string]bool
	reportedFull bool
}

func (r *resolver) noteRefusal(name string) {
	r.refusalMutex.Lock()
	defer r.refusalMutex.Unlock()
	if r.reportedFull || r.reported[name] {
		return
	}
	if len(r.reported) >= maximumReportedRefusals {
		r.reportedFull = true
		r.logger.Printf("resolver: logged %d refused names. Later refusals"+
			" are not logged", maximumReportedRefusals)
		return
	}
	if r.reported == nil {
		r.reported = make(map[string]bool)
	}
	r.reported[name] = true
	r.logger.Printf("resolver: %s is not in the allowlist. Add it to"+
		" egress.hosts in prison.toml", name)
}

func (r *resolver) resolves(name string) bool {
	return protocol.InZone(name) || r.allowList.current().HostMatches(name)
}

// isHostName limits the bytes because the tunnel puts the name into an HTTP
// request line.
func isHostName(name string) bool {
	for _, character := range []byte(name) {
		valid := character >= 'a' && character <= 'z' ||
			character >= '0' && character <= '9' ||
			character == '.' || character == '-' || character == '_'
		if !valid {
			return false
		}
	}
	return true
}

func (r *resolver) answer(packet []byte) ([]byte, bool) {
	var parser dnsmessage.Parser
	header, err := parser.Start(packet)
	if err != nil || header.Response {
		return nil, false
	}
	question, err := parser.Question()
	if err != nil {
		return nil, false
	}
	if _, err := parser.Question(); !errors.Is(err, dnsmessage.ErrSectionDone) {
		return nil, false
	}
	if question.Class != dnsmessage.ClassINET {
		return nil, false
	}
	name := normalizeName(question.Name.String())
	code := dnsmessage.RCodeSuccess
	var address netip.Addr
	haveAddress := false
	switch {
	case !isHostName(name):
		code = dnsmessage.RCodeNameError
	case !r.resolves(name):
		code = dnsmessage.RCodeNameError
		r.noteRefusal(name)
	case question.Type == dnsmessage.TypeA:
		address, haveAddress = r.sentinels.allocate(name)
		if !haveAddress {
			code = dnsmessage.RCodeServerFailure
		}
	}
	builder := dnsmessage.NewBuilder(make([]byte, 0, 512), dnsmessage.Header{
		ID:                 header.ID,
		Response:           true,
		OpCode:             header.OpCode,
		Authoritative:      true,
		RecursionDesired:   header.RecursionDesired,
		RecursionAvailable: true,
		RCode:              code,
	})
	builder.EnableCompression()
	if err := builder.StartQuestions(); err != nil {
		return nil, false
	}
	if err := builder.Question(question); err != nil {
		return nil, false
	}
	if haveAddress {
		if err := builder.StartAnswers(); err != nil {
			return nil, false
		}
		resourceHeader := dnsmessage.ResourceHeader{
			Name:  question.Name,
			Type:  dnsmessage.TypeA,
			Class: dnsmessage.ClassINET,
			TTL:   sentinelTTL,
		}
		resource := dnsmessage.AResource{A: address.As4()}
		if err := builder.AResource(resourceHeader, resource); err != nil {
			return nil, false
		}
	}
	response, err := builder.Finish()
	if err != nil {
		return nil, false
	}
	return response, true
}

func (r *resolver) serve(conn net.PacketConn) error {
	buffer := make([]byte, maximumQueryBytes)
	for {
		count, peer, err := conn.ReadFrom(buffer)
		if err != nil {
			return fmt.Errorf("cannot read DNS queries: %w", err)
		}
		if response, ok := r.answer(buffer[:count]); ok {
			_, _ = conn.WriteTo(response, peer)
		}
	}
}
