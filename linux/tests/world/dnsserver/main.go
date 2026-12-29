// Copyright 2026 Morgridge Institute for Research
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

// Command dnsserver is a DNS server, over TCP as htc-ccb asks, that gives
// every name the address in its argument:
//
//	dnsserver ADDRESS
//
// It listens on port 53.
package main

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"fmt"
	"io"
	"log"
	"net"
	"net/netip"
	"os"
)

func main() {
	if len(os.Args) != 2 {
		fmt.Fprintln(os.Stderr, "usage: dnsserver ADDRESS")
		os.Exit(2)
	}
	addr, err := netip.ParseAddr(os.Args[1])
	if err != nil || !addr.Is4() {
		fmt.Fprintln(os.Stderr, "dnsserver: not an IPv4 address:", os.Args[1])
		os.Exit(2)
	}
	l, err := net.Listen("tcp4", ":53") //nolint:gosec,noctx // it answers the whole test world, until it is killed
	if err != nil {
		log.Fatal(err)
	}
	for {
		c, err := l.Accept()
		if err != nil {
			log.Fatal(err)
		}
		go serve(c, addr)
	}
}

// serve answers each query on c until it closes.
func serve(c net.Conn, addr netip.Addr) {
	defer func() { _ = c.Close() }()
	r := bufio.NewReader(c)
	for {
		var size [2]byte
		if _, err := io.ReadFull(r, size[:]); err != nil {
			return
		}
		query := make([]byte, binary.BigEndian.Uint16(size[:]))
		if _, err := io.ReadFull(r, query); err != nil {
			return
		}
		answer, ok := Answer(query, addr)
		if !ok {
			log.Printf("%s: a query without a name", c.RemoteAddr())
			return
		}
		if _, err := c.Write(append(binary.BigEndian.AppendUint16(nil, uint16(len(answer))), answer...)); err != nil { //nolint:gosec // a query's own length and 16 more
			return
		}
	}
}

// Answer is the answer to query: addr for a query of type A, and nothing for
// any other.
func Answer(query []byte, addr netip.Addr) ([]byte, bool) {
	if len(query) < 12 {
		return nil, false
	}
	at := bytes.IndexByte(query[12:], 0)
	if at < 0 {
		return nil, false
	}
	end := 12 + at + 5 // the name, its type and its class
	isA := bytes.Equal(query[min(end-4, len(query)):min(end-2, len(query))], []byte{0, 1})
	end = min(end, len(query))
	count := uint16(0)
	if isA {
		count = 1
	}
	answer := append([]byte(nil), query[:2]...)
	for _, n := range []uint16{0x8180, 1, count, 0, 0} {
		answer = binary.BigEndian.AppendUint16(answer, n)
	}
	answer = append(answer, query[12:end]...)
	if isA {
		for _, n := range []uint16{0xc00c, 1, 1} {
			answer = binary.BigEndian.AppendUint16(answer, n)
		}
		answer = binary.BigEndian.AppendUint32(answer, 60)
		answer = binary.BigEndian.AppendUint16(answer, 4)
		a4 := addr.As4()
		answer = append(answer, a4[:]...)
	}
	return answer, true
}
