package egress

import (
	"crypto/rand"
	"encoding/binary"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"time"

	"golang.org/x/net/dns/dnsmessage"
)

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
