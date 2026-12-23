package guest

import (
	"crypto/rand"
	"encoding/binary"
	"errors"
	"fmt"
	"log"
	"net"
	"net/netip"
	"sync"
	"time"

	"golang.org/x/net/dns/dnsmessage"

	"prison/internal/broker/protocol"
)

const sentinelTTL = 60

const maximumQueryBytes = 4096

const maximumReportedRefusals = 1024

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
	return protocol.InZone(name) || r.allowList.Current().HostMatches(name)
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
		address, haveAddress = r.sentinels.Allocate(name)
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

func buildQuery(identifier uint16, name string,
	recordType dnsmessage.Type) ([]byte, error) {
	dnsName, err := dnsmessage.NewName(name + ".")
	if err != nil {
		return nil, err
	}
	builder := dnsmessage.NewBuilder(nil, dnsmessage.Header{
		ID:               identifier,
		RecursionDesired: true,
	})
	if err := builder.StartQuestions(); err != nil {
		return nil, err
	}
	question := dnsmessage.Question{
		Name:  dnsName,
		Type:  recordType,
		Class: dnsmessage.ClassINET,
	}
	if err := builder.Question(question); err != nil {
		return nil, err
	}
	return builder.Finish()
}

func parseAddressAnswer(packet []byte, wantID uint16, wantName string,
	wantType dnsmessage.Type) (dnsmessage.RCode, []netip.Addr, error) {
	var parser dnsmessage.Parser
	header, err := parser.Start(packet)
	if err != nil {
		return 0, nil, err
	}
	if !header.Response {
		return 0, nil, errors.New("DNS packet is not a response")
	}
	if header.ID != wantID {
		return 0, nil, fmt.Errorf("DNS response ID %d does not match query %d",
			header.ID, wantID)
	}
	question, err := parser.Question()
	if err != nil {
		return header.RCode, nil, err
	}
	if _, err := parser.Question(); !errors.Is(err, dnsmessage.ErrSectionDone) {
		return header.RCode, nil, errors.New("DNS response has extra questions")
	}
	if normalizeName(question.Name.String()) != normalizeName(wantName) ||
		question.Type != wantType || question.Class != dnsmessage.ClassINET {
		return header.RCode, nil, fmt.Errorf(
			"DNS response question %s does not match %s",
			question.Name.String(), wantName)
	}
	var addresses []netip.Addr
	for {
		answerHeader, err := parser.AnswerHeader()
		if errors.Is(err, dnsmessage.ErrSectionDone) {
			return header.RCode, addresses, nil
		}
		if err != nil {
			return header.RCode, addresses, err
		}
		if answerHeader.Type != dnsmessage.TypeA {
			if err := parser.SkipAnswer(); err != nil {
				return header.RCode, addresses, err
			}
			continue
		}
		resource, err := parser.AResource()
		if err != nil {
			return header.RCode, addresses, err
		}
		addresses = append(addresses, netip.AddrFrom4(resource.A))
	}
}

func randomDNSID() uint16 {
	var raw [2]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return uint16(time.Now().UnixNano())
	}
	return binary.BigEndian.Uint16(raw[:])
}

func queryResolver(address, name string,
	timeout time.Duration) ([]netip.Addr, error) {
	identifier := randomDNSID()
	packet, err := buildQuery(identifier, name, dnsmessage.TypeA)
	if err != nil {
		return nil, err
	}
	conn, err := net.DialTimeout("udp4", address, timeout)
	if err != nil {
		return nil, err
	}
	defer conn.Close()
	if err := conn.SetDeadline(time.Now().Add(timeout)); err != nil {
		return nil, err
	}
	if _, err := conn.Write(packet); err != nil {
		return nil, err
	}
	buffer := make([]byte, maximumQueryBytes)
	count, err := conn.Read(buffer)
	if err != nil {
		return nil, err
	}
	code, addresses, err := parseAddressAnswer(buffer[:count], identifier,
		name, dnsmessage.TypeA)
	if err != nil {
		return nil, err
	}
	if code != dnsmessage.RCodeSuccess {
		return nil, fmt.Errorf("%s answered %v for %s", address, code, name)
	}
	if len(addresses) == 0 {
		return nil, fmt.Errorf("%s returned no address for %s",
			address, name)
	}
	return addresses, nil
}
