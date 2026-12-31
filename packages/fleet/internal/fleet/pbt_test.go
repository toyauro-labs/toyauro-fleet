package fleet

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode"
	"unicode/utf8"
)

// pbtRNG is a small deterministic splitmix64 generator so failures reproduce
// on every Go version. Every property uses a fixed seed and case count.
type pbtRNG struct{ state uint64 }

func newPBTRNG(seed uint64) *pbtRNG { return &pbtRNG{state: seed} }

func (r *pbtRNG) next() uint64 {
	r.state += 0x9e3779b97f4a7c15
	z := r.state
	z = (z ^ (z >> 30)) * 0xbf58476d1ce4e5b9
	z = (z ^ (z >> 27)) * 0x94d049bb133111eb
	return z ^ (z >> 31)
}

func (r *pbtRNG) intn(n int) int {
	if n <= 0 {
		return 0
	}
	return int(r.next() % uint64(n))
}

func (r *pbtRNG) str(alphabet []rune, maxLen int) string {
	var b strings.Builder
	for i, n := 0, r.intn(maxLen+1); i < n; i++ {
		b.WriteRune(alphabet[r.intn(len(alphabet))])
	}
	return b.String()
}

func (r *pbtRNG) hex(n int) string {
	const digits = "0123456789abcdef"
	var b strings.Builder
	for i := 0; i < n; i++ {
		b.WriteByte(digits[r.intn(len(digits))])
	}
	return b.String()
}

var (
	pbtShellAlpha  = []rune("abcXYZ012 _-@%+=:,./~!$&*()[]{};'\"\\|<>?`#\t\n\r你好😀")
	pbtBodyAlpha   = []rune("abcXYZ012 \t\n\r\"\\<>{}[]'#$&;你好😀\x1b\x07\x7f\u0085")
	pbtHostAlpha   = []rune("abcXYZ019_.-")
	pbtServerAlpha = []rune("abcXYZ019_.-")
	pbtPaneAlpha   = []rune("/%@ abcdef0123-._\t\n\\")
)

func pbtValidHost(r *pbtRNG) string {
	first := "abcXYZ019_"
	rest := "abcXYZ019_.-"
	host := string(first[r.intn(len(first))]) + r.str([]rune(rest), 10)
	if r.intn(3) == 0 {
		host = "u_" + r.str([]rune(rest), 6) + "@" + host
	}
	return host
}

func pbtValidServer(r *pbtRNG) string {
	return string("abcXYZ019_"[r.intn(10)]) + r.str(pbtServerAlpha, 10)
}

func pbtValidPane(r *pbtRNG) string {
	var b strings.Builder
	b.WriteByte('%')
	for i, n := 0, 1+r.intn(4); i < n; i++ {
		b.WriteByte(byte('0' + r.intn(10)))
	}
	return b.String()
}

func pbtValidAddress(r *pbtRNG) string {
	host := pbtValidHost(r)
	if r.intn(3) == 0 {
		host = "."
	}
	return host + "/" + pbtValidServer(r) + "/" + pbtValidPane(r)
}

func TestPBTShellQuoting(t *testing.T) {
	r := newPBTRNG(0x5eed0001)
	for i := 0; i < 80; i++ {
		in := r.str(pbtShellAlpha, 30)
		out, err := exec.Command("sh", "-c", "printf %s "+quote(in)).Output()
		if err != nil || string(out) != in {
			t.Fatalf("quote(%q) -> %q, err %v", in, out, err)
		}
	}
	for i := 0; i < 60; i++ {
		args := make([]string, 1+r.intn(5))
		for j := range args {
			args[j] = r.str(pbtShellAlpha, 18)
		}
		script := "printf '%s\\000' " + shellJoin(args)
		out, err := exec.Command("sh", "-c", script).Output()
		if err != nil {
			t.Fatalf("shellJoin(%q) err %v", args, err)
		}
		got := strings.Split(string(out), "\x00")
		if len(got) > 0 && got[len(got)-1] == "" {
			got = got[:len(got)-1]
		}
		if !slices.Equal(got, args) {
			t.Fatalf("shellJoin(%q) -> %q", args, got)
		}
	}
}

func TestPBTParseAddress(t *testing.T) {
	r := newPBTRNG(0x5eed0002)
	for i := 0; i < 250; i++ {
		addr := pbtValidAddress(r)
		host, server, pane, err := ParseAddress(addr)
		if err != nil {
			t.Fatalf("ParseAddress(%q) err %v", addr, err)
		}
		if host+"/"+server+"/"+pane != addr {
			t.Fatalf("ParseAddress(%q) did not round trip: %q %q %q", addr, host, server, pane)
		}
	}
	for _, bad := range []string{
		"", "a/b", "/s/%1", "a//%1", "a/s/1", "a/b c/%1", "a/s/%1/x",
		"a/$(id)/%1", "-oProxyCommand=x/s/%1", "a b/s/%1", "a\nb/s/%1",
		"a\x00b/s/%1", "a@b@c/s/%1", "user@/s/%1", "@host/s/%1",
	} {
		if _, _, _, err := ParseAddress(bad); err == nil {
			t.Errorf("ParseAddress(%q) accepted", bad)
		}
	}
	for i := 0; i < 400; i++ {
		addr := r.str(pbtPaneAlpha, 25)
		host, server, pane, err := ParseAddress(addr)
		if err != nil {
			continue
		}
		if host != "." && !destRe.MatchString(host) {
			t.Fatalf("ParseAddress(%q) accepted unsafe host %q", addr, host)
		}
		if !ValidServer(server) || CheckPane(pane) != nil || host+"/"+server+"/"+pane != addr {
			t.Fatalf("ParseAddress(%q) returned %q %q %q", addr, host, server, pane)
		}
	}
}

func TestPBTBodyLimits(t *testing.T) {
	r := newPBTRNG(0x5eed0003)
	for i := 0; i < 200; i++ {
		body := r.str(pbtBodyAlpha, 48)
		err := CheckBody(body)
		if blank := strings.TrimSpace(body) == ""; blank && err == nil {
			t.Fatalf("CheckBody(%q) accepted blank body", body)
		}
		if len(body) > MaxBody && err == nil {
			t.Fatalf("CheckBody accepted %d bytes", len(body))
		}
		if err == nil && len(body) > MaxBody {
			t.Fatal("oversized body accepted")
		}
	}
	for _, size := range []int{0, 1, MaxBody - 1, MaxBody, MaxBody + 1, MaxBody + 100} {
		body := strings.Repeat("a", size)
		err := CheckBody(body)
		wantOK := size >= 1 && size <= MaxBody
		if (err == nil) != wantOK {
			t.Fatalf("CheckBody size %d: err=%v wantOK=%v", size, err, wantOK)
		}
		if got, err := ReadBody(body, strings.NewReader("unused")); (err == nil) != wantOK || (wantOK && got != body) {
			t.Fatalf("ReadBody value size %d: len=%d err=%v", size, len(got), err)
		}
		if got, err := ReadBody("-", strings.NewReader(body)); (err == nil) != wantOK || (wantOK && got != body) {
			t.Fatalf("ReadBody stdin size %d: len=%d err=%v", size, len(got), err)
		}
	}
	for _, blank := range []string{"", " ", "\t\n", "\u2003"} {
		if CheckBody(blank) == nil {
			t.Fatalf("CheckBody(%q) accepted", blank)
		}
	}
}

func pbtMessage(r *pbtRNG, id string) Message {
	created := time.Date(2026, 11, 1+r.intn(28), r.intn(24), r.intn(60), r.intn(60), r.intn(1_000_000), time.UTC).
		Format("2006-01-02T15:04:05.000000-07:00")
	var reply *string
	if r.intn(3) == 0 {
		x := r.hex(32)
		reply = &x
	}
	body := r.str(pbtBodyAlpha, 40)
	if body == "" {
		body = "x"
	}
	return Message{
		Version: messageVersion, ID: id, Thread: id, ReplyTo: reply,
		From: pbtValidAddress(r), ToPane: pbtValidPane(r), Created: created, Body: body,
	}
}

func TestPBTMessageFraming(t *testing.T) {
	r := newPBTRNG(0x5eed0004)
	if got := parseMessages(""); got == nil || len(got) != 0 {
		t.Fatalf("parseMessages empty = %#v", got)
	}
	for iter := 0; iter < 80; iter++ {
		var want []Message
		var lines []string
		for i, n := 0, r.intn(8); i < n; i++ {
			id := r.hex(32)
			m := pbtMessage(r, id)
			want = append(want, m)
			data, err := Marshal(m, "")
			if err != nil {
				t.Fatal(err)
			}
			lines = append(lines, Prefix+id+"\t"+string(data))
		}
		slices.SortFunc(want, func(a, b Message) int {
			if c := strings.Compare(a.Created, b.Created); c != 0 {
				return c
			}
			return strings.Compare(a.ID, b.ID)
		})
		// Interleave lines that must be skipped.
		badID := "xyz"
		bad := []string{
			"",
			"stray line",
			Prefix + r.hex(32) + "\tnot json",
			Prefix + r.hex(32) + "\t" + `{"version":2,"id":"` + r.hex(32) + `"}`,
			Prefix + badID + "\t" + `{"version":1,"id":"` + badID + `","to_pane":"%1","created":"x","body":"x"}`,
			Prefix + r.hex(32) + "\t" + `{"version":1,"id":"` + r.hex(32) + `"}`,
			Prefix + r.hex(32) + "\t",
			"other-" + r.hex(32) + "\t" + `{"version":1}`,
		}
		for i := range bad {
			pos := r.intn(len(lines) + 1)
			lines = slices.Insert(lines, pos, bad[i])
		}
		got := parseMessages(strings.Join(lines, "\n"))
		if len(got) != len(want) {
			t.Fatalf("iteration %d: got %d messages, want %d:\n got %+v\nwant %+v", iter, len(got), len(want), got, want)
		}
		for i := range got {
			a, b := got[i], want[i]
			if a.Version != b.Version || a.ID != b.ID || a.Thread != b.Thread || a.From != b.From ||
				a.ToPane != b.ToPane || a.Created != b.Created || a.Body != b.Body ||
				(a.ReplyTo == nil) != (b.ReplyTo == nil) || (a.ReplyTo != nil && *a.ReplyTo != *b.ReplyTo) {
				t.Fatalf("iteration %d message %d:\n got %+v\nwant %+v", iter, i, a, b)
			}
		}
		for _, m := range got {
			if checkID(m.ID) != nil {
				t.Fatalf("parseMessages returned invalid ID %q", m.ID)
			}
		}
	}
}

func TestPBTParsePanesRoundTripAndMalformed(t *testing.T) {
	r := newPBTRNG(0x5eed0005)
	alpha := []rune("abcXYZ019 _-./:@%#\"'\\你好😀\x1b")
	for i := 0; i < 200; i++ {
		fields := make([]string, 9)
		for j := range fields {
			fields[j] = r.str(alpha, 12)
		}
		p := Pane{
			Session: fields[0], Window: fields[1], PaneIndex: fields[2], Pane: fields[3],
			Command: fields[4], Name: fields[5], State: fields[6], InMode: fields[7], Connected: fields[8],
		}
		got := parsePanes(strings.Join(fields, "\t") + "\n")
		if len(got) != 1 || got[0] != p {
			t.Fatalf("round trip %q -> %+v", fields, got)
		}
	}
	for i := 0; i < 300; i++ {
		out := r.str(pbtPaneAlpha, 60)
		panes := parsePanes(out)
		if panes == nil {
			t.Fatal("parsePanes returned nil")
		}
		nonempty := 0
		for _, line := range strings.Split(strings.TrimRight(out, "\n"), "\n") {
			if line != "" {
				nonempty++
			}
		}
		if len(panes) != nonempty {
			t.Fatalf("parsePanes(%q) = %d panes, want %d", out, len(panes), nonempty)
		}
	}
}

func TestPBTParseProbe(t *testing.T) {
	r := newPBTRNG(0x5eed0006)
	for i := 0; i < 150; i++ {
		var b strings.Builder
		var wantServers []string
		seen := map[string]bool{}
		hasTmux := false
		stray := ""
		osName := ""
		for j, n := 0, r.intn(10); j < n; j++ {
			switch r.intn(7) {
			case 0:
				v := pbtValidServer(r)
				fmt.Fprintf(&b, "server=%s\n", v)
				if !strings.HasPrefix(v, "fleet-test-") && !seen[v] {
					seen[v] = true
					wantServers = append(wantServers, v)
				}
			case 1:
				v := "fleet-test-" + r.hex(12)
				fmt.Fprintf(&b, "server=%s\n", v)
			case 2:
				fmt.Fprintf(&b, "server=bad %s\n", r.str([]rune("a b/$()"), 8))
			case 3:
				if r.intn(2) == 0 {
					fmt.Fprintf(&b, "tmux=/usr/bin/tmux\n")
					hasTmux = true
				} else if r.intn(2) == 0 {
					fmt.Fprintf(&b, "tmux=\n")
				} else {
					fmt.Fprintf(&b, "tmux\n")
				}
			case 4:
				v := "/opt/homebrew/bin/tmux"
				fmt.Fprintf(&b, "stray=%s\n", v)
				if stray == "" {
					stray = v
				}
			case 5:
				v := string("DL"[r.intn(2)]) + "inux"
				fmt.Fprintf(&b, "os=%s\n", v)
				osName = v
			default:
				fmt.Fprintf(&b, "%s\n", r.str([]rune("abc /\t"), 10))
			}
		}
		p := parseProbe(b.String())
		slices.SortStableFunc(wantServers, func(a, b string) int {
			switch {
			case a == b:
				return 0
			case a == "default":
				return -1
			case b == "default":
				return 1
			}
			return strings.Compare(a, b)
		})
		if !slices.Equal(p.Servers, wantServers) {
			t.Fatalf("input:\n%s\nservers %v want %v", b.String(), p.Servers, wantServers)
		}
		if p.HasTmux != hasTmux || p.StrayTmux != stray {
			t.Fatalf("input:\n%s\nprobe %+v hasTmux=%v stray=%q", b.String(), p, hasTmux, stray)
		}
		if osName != "" && p.OS != osName {
			t.Fatalf("input:\n%s\nos %q want %q", b.String(), p.OS, osName)
		}
	}
	if p := parseProbe("tmux\nos=Darwin\n"); p.HasTmux {
		t.Fatal("a line without = must not claim tmux is installed")
	}
	if p := parseProbe("tmux=\nos=Darwin\n"); p.HasTmux {
		t.Fatal("an empty tmux= must not claim tmux is installed")
	}
}

func TestPBTParseDest(t *testing.T) {
	r := newPBTRNG(0x5eed0007)
	for i := 0; i < 200; i++ {
		host := pbtValidHost(r)
		port := 0
		dest := host
		if r.intn(2) == 0 {
			port = 1 + r.intn(65535)
			dest += fmt.Sprintf(":%d", port)
		}
		gotHost, gotPort, err := ParseDest(dest)
		if err != nil || gotHost != host || gotPort != port {
			t.Fatalf("ParseDest(%q) = %q %d %v", dest, gotHost, gotPort, err)
		}
	}
	for _, bad := range []string{"", "-oProxyCommand=x", "a b", "h:0", "h:70000", "h:x", "a/b", "$(id)", "u@-x", "h:+22", "h:-22", "h: 22", "h:22 ", "h:1e2", "h::22", "h:22:33"} {
		if _, _, err := ParseDest(bad); err == nil {
			t.Errorf("ParseDest(%q) accepted", bad)
		}
	}
	for i := 0; i < 400; i++ {
		dest := r.str([]rune("abcXYZ019:@._-+ "), 16)
		host, port, err := ParseDest(dest)
		if err != nil {
			continue
		}
		if !destRe.MatchString(host) {
			t.Fatalf("ParseDest(%q) accepted host %q", dest, host)
		}
		if _, _, found := strings.Cut(dest, ":"); found {
			for _, c := range dest[len(host)+1:] {
				if c < '0' || c > '9' {
					t.Fatalf("ParseDest(%q) accepted non-digit port", dest)
				}
			}
			if port < 1 || port > 65535 {
				t.Fatalf("ParseDest(%q) port %d", dest, port)
			}
		} else if port != 0 {
			t.Fatalf("ParseDest(%q) port %d without colon", dest, port)
		}
	}
}

func TestPBTParseNodesAndSave(t *testing.T) {
	r := newPBTRNG(0x5eed0008)
	t.Setenv("FLEET_CONFIG", filepath.Join(t.TempDir(), "sub", "config.json"))
	for iter := 0; iter < 30; iter++ {
		n := 1 + r.intn(4)
		var want []Node
		var entries []map[string]any
		for i := 0; i < n; i++ {
			node := Node{Name: fmt.Sprintf("n%d", i), Server: "default"}
			if r.intn(3) != 0 {
				node.Server = pbtValidServer(r)
			}
			e := map[string]any{"name": node.Name, "server": node.Server}
			if r.intn(2) == 0 {
				node.Host = pbtValidHost(r)
				e["host"] = node.Host
				if r.intn(2) == 0 {
					node.Port = 1 + r.intn(65535)
					e["port"] = node.Port
				}
			} else if r.intn(2) == 0 {
				e["host"] = nil
			}
			if node.Host != "" && r.intn(2) == 0 {
				node.ReturnHost = pbtValidHost(r)
				e["return_host"] = node.ReturnHost
			}
			want = append(want, node)
			entries = append(entries, e)
		}
		data, err := json.Marshal(map[string]any{"nodes": entries})
		if err != nil {
			t.Fatal(err)
		}
		got, err := parseNodes(data)
		if err != nil || !slices.Equal(got, want) {
			t.Fatalf("parseNodes %s -> %+v, %v; want %+v", data, got, err, want)
		}
		if err := SaveNodes(want); err != nil {
			t.Fatal(err)
		}
		loaded, err := LoadNodes()
		if err != nil || !slices.Equal(loaded, want) {
			t.Fatalf("SaveNodes round trip %+v -> %+v, %v", want, loaded, err)
		}
	}
	for _, bad := range []string{
		`null`, `[]`, `{`, `{}`, `{"nodes":[]}`, `{"nodes":null}`,
		`{"nodes":[{}]}`,
		`{"nodes":[{"host":"a"}]}`,
		`{"nodes":[{"name":"a"},{"name":"a"}]}`,
		`{"nodes":[{"name":"a","host":"-oProxyCommand=x"}]}`,
		`{"nodes":[{"name":"a","host":""}]}`,
		`{"nodes":[{"name":"a","host":"a b"}]}`,
		`{"nodes":[{"name":"a","host":"a/b"}]}`,
		`{"nodes":[{"name":"a","host":"a@b@c"}]}`,
		`{"nodes":[{"name":"a","return_host":"-x"}]}`,
		`{"nodes":[{"name":"a","return_host":"a b"}]}`,
		`{"nodes":[{"name":"a","return_host":"a/b"}]}`,
		`{"nodes":[{"name":"a","server":"b c"}]}`,
		`{"nodes":[{"name":"a","server":"."}]}`,
		`{"nodes":[{"name":"a","server":".."}]}`,
		`{"nodes":[{"name":"a","host":"h","port":0}]}`,
		`{"nodes":[{"name":"a","host":"h","port":70000}]}`,
		`{"nodes":[{"name":"a","port":22}]}`,
	} {
		if _, err := parseNodes([]byte(bad)); err == nil {
			t.Errorf("parseNodes accepted %s", bad)
		}
	}
	alphabet := []rune("{}[]\":,truefalsnul0123abc-@ \n\t")
	for i := 0; i < 200; i++ {
		raw := r.str(alphabet, 40)
		nodes, err := parseNodes([]byte(raw))
		if err != nil {
			continue
		}
		if len(nodes) == 0 {
			t.Fatalf("parseNodes(%q) returned empty list", raw)
		}
		names := map[string]bool{}
		for _, n := range nodes {
			if strings.TrimSpace(n.Name) == "" || names[n.Name] {
				t.Fatalf("parseNodes(%q) bad name %q", raw, n.Name)
			}
			names[n.Name] = true
			if !ValidServer(n.Server) {
				t.Fatalf("parseNodes(%q) bad server %q", raw, n.Server)
			}
			if n.Host != "" && !destRe.MatchString(n.Host) {
				t.Fatalf("parseNodes(%q) bad host %q", raw, n.Host)
			}
			if n.ReturnHost != "" && !destRe.MatchString(n.ReturnHost) {
				t.Fatalf("parseNodes(%q) bad return_host %q", raw, n.ReturnHost)
			}
			if n.Port != 0 && (n.Port < 1 || n.Port > 65535 || n.Host == "") {
				t.Fatalf("parseNodes(%q) bad port %d", raw, n.Port)
			}
		}
	}
}

func TestPBTParsePeers(t *testing.T) {
	r := newPBTRNG(0x5eed0009)
	primary := []string{"100.1.1.1", "100.2.2.2", "100.3.3.3"}
	for iter := 0; iter < 100; iter++ {
		peerMap := map[string]any{}
		wantCount := 0
		for i, n := 0, r.intn(7); i < n; i++ {
			ips := []string{}
			if r.intn(5) != 0 {
				ip := primary[r.intn(len(primary))]
				if r.intn(5) == 0 {
					ip = ""
				}
				ips = append(ips, ip)
				if ip != "" {
					wantCount++
				}
			}
			name := string("abcXYZ"[r.intn(6)]) + r.str([]rune("abcXY019-"), 6)
			dns := name + ".x.ts.net."
			if r.intn(4) == 0 {
				dns = ""
			}
			peerMap[fmt.Sprintf("k%d", i)] = map[string]any{
				"HostName": name, "DNSName": dns, "OS": r.str([]rune("linuxmacOS \x1b\n"), 8),
				"TailscaleIPs": ips, "Online": r.intn(2) == 0,
			}
		}
		data, err := json.Marshal(map[string]any{"Peer": peerMap})
		if err != nil {
			t.Fatal(err)
		}
		peers, err := parsePeers(data)
		if err != nil {
			t.Fatal(err)
		}
		if len(peers) != wantCount {
			t.Fatalf("parsePeers got %d peers want %d: %s", len(peers), wantCount, data)
		}
		for _, p := range peers {
			if p.IP == "" {
				t.Fatalf("parsePeers kept empty IP: %+v", p)
			}
			for _, s := range []string{p.Name, p.OS, p.IP} {
				if Visible(s) != s {
					t.Fatalf("parsePeers returned unsanitized %q", s)
				}
			}
		}
		for i := 1; i < len(peers); i++ {
			a, b := peers[i-1], peers[i]
			ok := false
			switch {
			case a.Online != b.Online:
				ok = a.Online
			case a.Name != b.Name:
				ok = a.Name < b.Name
			default:
				ok = a.IP <= b.IP
			}
			if !ok {
				t.Fatalf("parsePeers not sorted: %+v before %+v", a, b)
			}
		}
	}
	peers, err := parsePeers([]byte(`{"Peer":{"a":{"HostName":"h","TailscaleIPs":[""]}}}`))
	if err != nil || len(peers) != 0 {
		t.Fatalf("blank Tailscale IP should be skipped: %+v, %v", peers, err)
	}
	for _, malformed := range []string{`{`, `[]`, `{"Peer":[]}`, `{"Peer":{"a":1}}`} {
		if _, err := parsePeers([]byte(malformed)); err == nil {
			t.Errorf("parsePeers accepted %s", malformed)
		}
	}
}

func TestPBTVisible(t *testing.T) {
	r := newPBTRNG(0x5eed000a)
	extra := []rune("\x00\x07\x1b\x7f\u0080\u0085\u009f\u200b\u202e\u2028\u2029\u2066\ufeff")
	for i := 0; i < 300; i++ {
		var b strings.Builder
		for j, n := 0, r.intn(40); j < n; j++ {
			if r.intn(3) == 0 {
				b.WriteRune(extra[r.intn(len(extra))])
			} else {
				b.WriteRune(rune(r.intn(0x3000)))
			}
		}
		in := b.String()
		out := Visible(in)
		for _, c := range out {
			if !unicode.IsGraphic(c) {
				t.Fatalf("Visible(%q) = %q contains non-graphic %U", in, out, c)
			}
		}
		if Visible(out) != out {
			t.Fatalf("Visible not idempotent: %q -> %q", in, out)
		}
		if utf8.RuneCountInString(out) != utf8.RuneCountInString(in) {
			t.Fatalf("Visible changed rune count: %q -> %q", in, out)
		}
		body := VisibleBody(in)
		if strings.ContainsRune(body, '\r') {
			t.Fatalf("VisibleBody(%q) kept CR: %q", in, body)
		}
		for _, line := range strings.Split(body, "\n") {
			if Visible(line) != line {
				t.Fatalf("VisibleBody line %q not visible", line)
			}
		}
		if strings.Count(body, "\n") != strings.Count(in, "\n") {
			t.Fatalf("VisibleBody changed line count: %q -> %q", in, body)
		}
	}
}

func TestPBTMarshal(t *testing.T) {
	r := newPBTRNG(0x5eed000b)
	for i := 0; i < 150; i++ {
		m := pbtMessage(r, r.hex(32))
		if i%2 == 0 {
			m.Body = "<>&" + m.Body
		}
		indent := ""
		if i%3 == 0 {
			indent = "  "
		}
		data, err := Marshal(m, indent)
		if err != nil {
			t.Fatal(err)
		}
		if bytes.HasSuffix(data, []byte("\n")) {
			t.Fatalf("Marshal kept trailing newline: %q", data)
		}
		if strings.Contains(m.Body, "<>&") && bytes.Contains(data, []byte(`\u003c`)) {
			t.Fatalf("Marshal HTML-escaped body: %s", data)
		}
		var got Message
		if err := json.Unmarshal(data, &got); err != nil {
			t.Fatal(err)
		}
		if got.Version != m.Version || got.ID != m.ID || got.Thread != m.Thread ||
			got.From != m.From || got.ToPane != m.ToPane || got.Created != m.Created || got.Body != m.Body ||
			(got.ReplyTo == nil) != (m.ReplyTo == nil) ||
			(m.ReplyTo != nil && *got.ReplyTo != *m.ReplyTo) {
			t.Fatalf("round trip mismatch:\n got %+v\nwant %+v", got, m)
		}
	}
}

func TestPBTValidServer(t *testing.T) {
	r := newPBTRNG(0x5eed000c)
	for i := 0; i < 300; i++ {
		s := r.str([]rune("abcXYZ019_.- /$'\x00\t\n"), 14)
		valid := ValidServer(s)
		legal := s != "" && s != "." && s != ".." && !strings.ContainsAny(s, " /$'\x00\t\n")
		if valid != legal {
			t.Fatalf("ValidServer(%q) = %v, want %v", s, valid, legal)
		}
	}
	if !ValidServer("default") || !ValidServer("vibe_1") || ValidServer("..") || ValidServer(".") {
		t.Fatal("server name acceptance regression")
	}
}

func pbtStartTmux(t *testing.T, server string, sessions ...string) {
	t.Helper()
	if _, err := exec.LookPath("tmux"); err != nil {
		t.Skip("no tmux")
	}
	dir, err := os.MkdirTemp("", "fl")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	t.Setenv("TMUX_TMPDIR", dir)
	t.Setenv("TMUX", "")
	for _, s := range sessions {
		if out, err := exec.Command("tmux", "-L", server, "-f", "/dev/null", "new-session", "-d", "-s", s, "sleep 120").CombinedOutput(); err != nil {
			t.Fatalf("tmux new-session %s: %v: %s", s, err, out)
		}
	}
	t.Cleanup(func() { exec.Command("tmux", "-L", server, "kill-server").Run() })
}

func TestPBTSnapshotSanitizesControlFields(t *testing.T) {
	const server = "pbtctl"
	pbtStartTmux(t, server, "s")
	target := Target{Server: server}
	panes, err := ListPanes(target)
	if err != nil || len(panes) != 1 {
		t.Fatalf("ListPanes: %+v %v", panes, err)
	}
	pane := panes[0].Pane
	evil := "line1\nline2\tcol\rCR\x1b[31m手机"
	for _, kv := range [][2]string{{"@pane_name", evil}, {"@agent_adon_state", "wo\nrking"}, {"@agent_adon_connected", "1"}} {
		if out, err := exec.Command("tmux", "-L", server, "set-option", "-p", "-t", pane, kv[0], kv[1]).CombinedOutput(); err != nil {
			t.Fatalf("set-option %s: %v: %s", kv[0], err, out)
		}
	}
	panes, err = ListPanes(target)
	if err != nil || len(panes) != 1 {
		t.Fatalf("ListPanes with control names: %+v %v", panes, err)
	}
	got := panes[0]
	if got.Pane != pane || got.Connected != "1" || got.InMode != "0" {
		t.Fatalf("pane fields shifted: %+v", got)
	}
	if got.Name != "line1 line2 col CR\x1b[31m手机" || got.State != "wo rking" {
		t.Fatalf("control fields not sanitized: name=%q state=%q", got.Name, got.State)
	}
	spanes, mail, err := Snapshot(target)
	if err != nil || len(spanes) != 1 || spanes[0] != got || len(mail) != 0 {
		t.Fatalf("Snapshot: %+v %+v %v", spanes, mail, err)
	}
	from := "./" + server + "/" + pane
	if _, err := Send(target, pane, from, "body\nwith\ttabs"); err != nil {
		t.Fatal(err)
	}
	spanes, mail, err = Snapshot(target)
	if err != nil || len(spanes) != 1 || len(mail) != 1 || mail[0].Body != "body\nwith\ttabs" {
		t.Fatalf("Snapshot with message: %+v %+v %v", spanes, mail, err)
	}
	msgs, err := Messages(target)
	if err != nil || len(msgs) != 1 || msgs[0].Body != "body\nwith\ttabs" {
		t.Fatalf("Messages: %+v %v", msgs, err)
	}
}

func TestPBTMessagesUnavailableServer(t *testing.T) {
	if _, err := exec.LookPath("tmux"); err != nil {
		t.Skip("no tmux")
	}
	dir, err := os.MkdirTemp("", "fl")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	t.Setenv("TMUX_TMPDIR", dir)
	t.Setenv("TMUX", "")
	if msgs, err := Messages(Target{Server: "nosuch"}); err == nil {
		t.Fatalf("Messages on a missing server returned %+v, nil", msgs)
	}
}

func TestPBTReplyTargetPreservesPort(t *testing.T) {
	r := newPBTRNG(0x5eed000d)
	for i := 0; i < 100; i++ {
		port := 0
		if i%2 == 0 {
			port = 1 + r.intn(65535)
		}
		host := ""
		if i%3 != 0 {
			host = pbtValidHost(r)
		}
		server := pbtValidServer(r)
		got := replyTarget(Target{Host: host, Server: pbtValidServer(r), Port: port}, ".", server)
		want := Target{Host: host, Server: server, Port: port}
		if got != want {
			t.Fatalf("dot reply target lost port: got %+v want %+v", got, want)
		}
		explicit := pbtValidHost(r)
		got = replyTarget(Target{Host: host, Server: pbtValidServer(r), Port: port}, explicit, server)
		want = Target{Host: explicit, Server: server}
		if got != want {
			t.Fatalf("explicit reply target: got %+v want %+v", got, want)
		}
	}
}

func TestPBTInboxStateTransitions(t *testing.T) {
	const server = "pbtstate"
	pbtStartTmux(t, server, "one", "two")
	r := newPBTRNG(0x5eed000e)
	target := Target{Server: server}
	panes, err := ListPanes(target)
	if err != nil || len(panes) != 2 {
		t.Fatalf("ListPanes: %+v %v", panes, err)
	}
	ids := []string{panes[0].Pane, panes[1].Pane}

	type modelMsg struct {
		Body, From, Thread string
		ReplyTo            *string
	}
	state := map[string]map[string]modelMsg{ids[0]: {}, ids[1]: {}}
	checkInbox := func(pane string) {
		t.Helper()
		msgs, err := Inbox(target, pane)
		if err != nil {
			t.Fatalf("Inbox(%s): %v", pane, err)
		}
		if len(msgs) != len(state[pane]) {
			t.Fatalf("Inbox(%s) has %d messages, want %d: %+v", pane, len(msgs), len(state[pane]), msgs)
		}
		seen := map[string]bool{}
		for i, m := range msgs {
			if i > 0 {
				prev := msgs[i-1]
				if c := strings.Compare(prev.Created, m.Created); c > 0 || (c == 0 && prev.ID > m.ID) {
					t.Fatalf("Inbox not sorted: %+v before %+v", prev, m)
				}
			}
			if seen[m.ID] {
				t.Fatalf("duplicate message ID %s", m.ID)
			}
			seen[m.ID] = true
			exp, ok := state[pane][m.ID]
			if !ok {
				t.Fatalf("unexpected message %s in %s", m.ID, pane)
			}
			if m.ToPane != pane || m.Body != exp.Body || m.From != exp.From || m.Thread != exp.Thread ||
				(m.ReplyTo == nil) != (exp.ReplyTo == nil) || (m.ReplyTo != nil && *m.ReplyTo != *exp.ReplyTo) {
				t.Fatalf("message mismatch on %s:\n got %+v\nwant %+v", pane, m, exp)
			}
		}
	}

	for step := 0; step < 20; step++ {
		total := len(state[ids[0]]) + len(state[ids[1]])
		switch op := r.intn(10); {
		case op < 5 || total == 0:
			to, fromPane := ids[r.intn(2)], ids[r.intn(2)]
			from := "./" + server + "/" + fromPane
			body := "m" + r.str(pbtBodyAlpha, 20)
			receipt, err := Send(target, to, from, body)
			if err != nil {
				t.Fatalf("step %d Send: %v", step, err)
			}
			if !receipt.Stored || receipt.ToPane != to || receipt.Server != server || receipt.Host != "local" ||
				receipt.ID != receipt.Thread || checkID(receipt.ID) != nil {
				t.Fatalf("step %d receipt: %+v", step, receipt)
			}
			state[to][receipt.ID] = modelMsg{Body: body, From: from, Thread: receipt.Thread}
		case op < 8:
			type tracked struct {
				pane, id string
				msg      modelMsg
			}
			var all []tracked
			for _, p := range ids {
				for id, m := range state[p] {
					all = append(all, tracked{p, id, m})
				}
			}
			pick := all[r.intn(len(all))]
			pane := pick.pane
			if r.intn(3) == 0 {
				pane = ids[0]
				if pane == pick.pane {
					pane = ids[1]
				}
			}
			err := Ack(target, pane, pick.id)
			if pane != pick.pane {
				if err == nil {
					t.Fatalf("step %d Ack on wrong pane %s succeeded for %s", step, pane, pick.id)
				}
			} else {
				if err != nil {
					t.Fatalf("step %d Ack %s: %v", step, pick.id, err)
				}
				delete(state[pick.pane], pick.id)
			}
		default:
			var selPane, selID string
			var selMsg modelMsg
			for _, p := range ids {
				for id, m := range state[p] {
					selPane, selID, selMsg = p, id, m
					if r.intn(2) == 0 {
						break
					}
				}
				if selPane != "" && r.intn(2) == 0 {
					break
				}
			}
			if selPane == "" {
				continue
			}
			from := "./" + server + "/" + selPane
			body := "r" + r.str(pbtBodyAlpha, 20)
			receipt, err := Reply(target, selPane, selID, from, body)
			if err != nil {
				t.Fatalf("step %d Reply: %v", step, err)
			}
			_, srv, dest, err := ParseAddress(selMsg.From)
			if err != nil {
				t.Fatalf("step %d bad model From %q: %v", step, selMsg.From, err)
			}
			if !receipt.Stored || receipt.ToPane != dest || receipt.Server != srv ||
				receipt.Thread != selMsg.Thread || checkID(receipt.ID) != nil {
				t.Fatalf("step %d reply receipt: %+v", step, receipt)
			}
			replyTo := selID
			state[dest][receipt.ID] = modelMsg{Body: body, From: from, Thread: receipt.Thread, ReplyTo: &replyTo}
		}
		checkInbox(ids[r.intn(2)])
	}
	checkInbox(ids[0])
	checkInbox(ids[1])
}
