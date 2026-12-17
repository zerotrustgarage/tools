package server

import (
	"bufio"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"path"
	"strings"
	"time"

	"golang.org/x/crypto/ssh"

	"github.com/zerotrustgarage/tools/tftp/internal/store"
)

// SCP is the legacy rcp-style protocol that OpenSSH scp speaks with -O, and that network devices such
// as FortiOS use. It has no RFC; this follows the protocol as OpenSSH documents and implements it:
// the receiving side ("sink", scp -t) acknowledges every step with one zero byte; the sending side
// ("source", scp -f) sends a "C<mode> <size> <name>" line, the data and a zero byte per file, with
// optional "T<mtime> 0 <atime> 0" lines before it. "D"/"E" lines enter and leave folders (recursion,
// which this server refuses). A step that fails is answered with "\x01text\n" (the peer reports it and
// continues) or "\x02text\n" (fatal).

// scpMaxLine bounds one control line: a name of at most 1024 bytes plus mode and size.
const scpMaxLine = 1100

// scpCommand is a parsed "scp [-v] [-p] [-d] -t|-f [--] PATH" command line.
type scpCommand struct {
	Sink     bool // -t: the client uploads to this server
	Dir      bool // -d: the target must be a folder
	Preserve bool // -p: send modification times
	Verbose  bool
	Path     string
}

var errSCPRecursive = errors.New("recursive copies are not supported; copy one file at a time")

// isSCPCommand reports whether an exec request names scp at all, so a malformed scp command gets an
// explanation instead of a bare refusal.
func isSCPCommand(line string) bool {
	return line == "scp" || strings.HasPrefix(line, "scp ") || strings.HasPrefix(line, "scp\t")
}

// parseSCPCommand reads the command an scp client asks the server to run. Nothing is executed: the
// command only selects the direction and path, so anything beyond the flags scp itself sends is refused.
func parseSCPCommand(line string) (scpCommand, error) {
	var c scpCommand
	if len(line) > 4096 {
		return c, errors.New("command too long")
	}
	words, e := shellWords(line)
	if e != nil {
		return c, e
	}
	if len(words) == 0 || words[0] != "scp" {
		return c, errors.New("only scp may run")
	}
	to, from := false, false
	i := 1
	for ; i < len(words); i++ {
		w := words[i]
		if w == "--" {
			i++
			break
		}
		if len(w) < 2 || w[0] != '-' {
			break
		}
		for _, f := range w[1:] {
			switch f {
			case 'v':
				c.Verbose = true
			case 'p':
				c.Preserve = true
			case 'd':
				c.Dir = true
			case 't':
				to = true
			case 'f':
				from = true
			case 'r':
				return c, errSCPRecursive
			default:
				return c, fmt.Errorf("option -%s is not supported", printable(string(f), 8))
			}
		}
	}
	if to == from {
		return c, errors.New("exactly one of -t and -f is required")
	}
	if len(words)-i != 1 {
		return c, errors.New("exactly one path is required")
	}
	c.Sink, c.Path = to, words[i]
	if c.Path == "" {
		c.Path = "."
	}
	return c, nil
}

// scpShellSpecial lists characters a POSIX shell would interpret outside quotes. scp clients quote
// paths that contain them; an unquoted one means the client expected a shell, which this server is not.
const scpShellSpecial = "|&;<>()$`*?[]{}!#~^"

// shellWords splits a command line with the minimum of POSIX shell quoting scp clients use: single
// quotes, double quotes without expansion and backslash escapes. Expansions are refused, not performed.
func shellWords(s string) ([]string, error) {
	var words []string
	var cur strings.Builder
	in := false
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c < 0x20 && c != '\t' || c == 0x7f {
			return nil, errors.New("control character in command")
		}
		switch {
		case c == ' ' || c == '\t':
			if in {
				words = append(words, cur.String())
				cur.Reset()
				in = false
			}
		case c == '\'':
			j := strings.IndexByte(s[i+1:], '\'')
			if j < 0 {
				return nil, errors.New("unterminated quote")
			}
			if strings.ContainsFunc(s[i+1:i+1+j], func(r rune) bool { return r < 0x20 || r == 0x7f }) {
				return nil, errors.New("control character in command")
			}
			cur.WriteString(s[i+1 : i+1+j])
			i += j + 1
			in = true
		case c == '"':
			in = true
			closed := false
			for i++; i < len(s); i++ {
				d := s[i]
				switch {
				case d < 0x20 || d == 0x7f:
					return nil, errors.New("control character in command")
				case d == '"':
					closed = true
				case d == '$' || d == '`':
					return nil, errors.New("shell expansion is not supported")
				case d == '\\' && i+1 < len(s) && strings.IndexByte("$`\"\\", s[i+1]) >= 0:
					i++
					cur.WriteByte(s[i])
				default:
					cur.WriteByte(d)
				}
				if closed {
					break
				}
			}
			if !closed {
				return nil, errors.New("unterminated quote")
			}
		case c == '\\':
			if i+1 >= len(s) || s[i+1] < 0x20 || s[i+1] == 0x7f {
				return nil, errors.New("dangling escape")
			}
			i++
			cur.WriteByte(s[i])
			in = true
		case strings.IndexByte(scpShellSpecial, c) >= 0:
			return nil, fmt.Errorf("unquoted shell character %q is not supported", c)
		default:
			cur.WriteByte(c)
			in = true
		}
	}
	if in {
		words = append(words, cur.String())
	}
	return words, nil
}

// scpControl is one decoded control line.
type scpControl struct {
	Kind         byte // 'C', 'D', 'E', 'T', 1 (warning) or 2 (fatal error)
	Mode         uint32
	Size         int64
	Name         string
	Mtime, Atime int64
	Text         string
}

// parseSCPControl decodes one control line without its trailing newline.
func parseSCPControl(line []byte) (scpControl, error) {
	var c scpControl
	bad := errors.New("malformed scp control line")
	if len(line) == 0 || len(line) > scpMaxLine {
		return c, bad
	}
	c.Kind = line[0]
	rest := string(line[1:])
	switch c.Kind {
	case 1, 2:
		c.Text = rest
		return c, nil
	case 'E':
		if rest != "" {
			return c, bad
		}
		return c, nil
	case 'T':
		f := strings.Split(rest, " ")
		if len(f) != 4 {
			return c, bad
		}
		var v [4]int64
		for i, s := range f {
			n, ok := decimal(s, 18)
			if !ok || (i == 1 || i == 3) && n > 999999 {
				return c, bad
			}
			v[i] = n
		}
		c.Mtime, c.Atime = v[0], v[2]
		return c, nil
	case 'C', 'D':
		mode, rest, ok := strings.Cut(rest, " ")
		if !ok || len(mode) < 1 || len(mode) > 4 {
			return c, bad
		}
		for _, d := range mode {
			if d < '0' || d > '7' {
				return c, bad
			}
			c.Mode = c.Mode<<3 | uint32(d-'0')
		}
		size, name, ok := strings.Cut(rest, " ")
		if !ok {
			return c, bad
		}
		if c.Size, ok = decimal(size, 18); !ok {
			return c, bad
		}
		// The name is one path element: never a path, never "." or "..".
		if name == "" || name == "." || name == ".." || strings.ContainsAny(name, "/\x00\n") {
			return c, bad
		}
		c.Name = name
		return c, nil
	}
	return c, bad
}

// decimal parses 1 to max ASCII digits; max 18 keeps the value inside int64.
func decimal(s string, max int) (int64, bool) {
	if len(s) == 0 || len(s) > max {
		return 0, false
	}
	var n int64
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return 0, false
		}
		n = n*10 + int64(s[i]-'0')
	}
	return n, true
}

// readSCPLine reads one control line, newline excluded, refusing lines over scpMaxLine.
func readSCPLine(r *bufio.Reader) ([]byte, error) {
	var b []byte
	for {
		c, e := r.ReadByte()
		if e != nil {
			if e == io.EOF && len(b) > 0 {
				e = io.ErrUnexpectedEOF
			}
			return b, e
		}
		if c == '\n' {
			return b, nil
		}
		if len(b) >= scpMaxLine {
			return b, errors.New("scp control line too long")
		}
		b = append(b, c)
	}
}

// scpAck reads the peer's response to one step: a zero byte, or a warning or error line.
func scpAck(r *bufio.Reader) error {
	c, e := r.ReadByte()
	if e != nil {
		return e
	}
	if c == 0 {
		return nil
	}
	if c == 1 || c == 2 {
		line, _ := readSCPLine(r)
		return &scpPeerError{level: c, text: printable(string(line), 200)}
	}
	return errors.New("scp protocol error")
}

// scpPeerError is a warning (level 1) or fatal error (level 2) line from the peer.
type scpPeerError struct {
	level byte
	text  string
}

func (e *scpPeerError) Error() string { return "peer: " + e.text }

// scpError sends a warning (level 1) or fatal error (level 2) line.
func scpError(w io.Writer, level byte, text string) {
	io.WriteString(w, string([]byte{level})+"scp: "+printable(text, 400)+"\n")
}

// scp runs one scp command and returns its exit status.
func (k *sshConn) scp(ch ssh.Channel, c scpCommand) uint32 {
	r := bufio.NewReaderSize(ch, 32*1024)
	if c.Sink {
		return k.scpReceive(ch, r, c)
	}
	return k.scpSend(ch, r, c)
}

// scpSend is the source side for a device download (scp -f): one file, never a folder.
func (k *sshConn) scpSend(ch ssh.Channel, br *bufio.Reader, c scpCommand) uint32 {
	started := time.Now()
	r := k.base("read", c.Path)
	defer k.finish(&r, started)
	// The sink speaks first: one zero byte when it is ready.
	if e := scpAck(br); e != nil {
		r.Result, r.Reason = "aborted", "peer-error"
		return 1
	}
	name, mapped, file, reason := k.openServed(c.Path)
	if name != "" {
		r.Name = name
	}
	if mapped != name {
		r.MappedName = mapped
	}
	if reason != "" {
		r.Reason = reason
		text := map[string]string{"is-a-folder": "is a folder; recursive copies are not supported", "not-found": "no such file"}[reason]
		if text == "" {
			text = "file unavailable: " + reason
		}
		scpError(ch, 1, c.Path+": "+text)
		return 1
	}
	defer file.Close()
	info, e := file.Stat()
	if e != nil {
		r.Reason = "access-denied"
		scpError(ch, 1, c.Path+": file unavailable")
		return 1
	}
	fail := func(reason string) uint32 {
		r.Result, r.Reason = "aborted", reason
		if k.ctx.Err() != nil {
			r.Reason = "session-ended"
		}
		return 1
	}
	if c.Preserve {
		m := info.ModTime().Unix()
		if _, e = fmt.Fprintf(ch, "T%d 0 %d 0\n", m, m); e != nil || scpAck(br) != nil {
			return fail("peer-error")
		}
	}
	size := info.Size()
	if _, e = fmt.Fprintf(ch, "C0644 %d %s\n", size, path.Base(name)); e != nil {
		return fail("transfer-failed")
	}
	if e = scpAck(br); e != nil {
		return fail("peer-error")
	}
	h := sha256.New()
	n, e := io.CopyN(ch, io.TeeReader(k.s.progressReader(file, r), h), size)
	r.Bytes, r.SHA256 = n, hex.EncodeToString(h.Sum(nil))
	if e != nil {
		// The file shrank or the channel failed; the sink cannot be resynchronized.
		scpError(ch, 2, c.Path+": read failed")
		return fail("transfer-failed")
	}
	if _, e = ch.Write([]byte{0}); e != nil {
		return fail("transfer-failed")
	}
	if e = scpAck(br); e != nil {
		return fail("peer-error")
	}
	r.Result = "complete"
	return 0
}

// scpReceive is the sink side for a device upload (scp -t). Files land only in the drop box.
func (k *sshConn) scpReceive(ch ssh.Channel, br *bufio.Reader, c scpCommand) uint32 {
	if k.s.drop == nil {
		k.refuse("write", c.Path, "write-disabled", nil)
		scpError(ch, 1, "uploads are not enabled for this session")
		return 1
	}
	target, e := virtualPath(c.Path)
	if e != nil {
		k.refuse("write", c.Path, "name-policy", nil)
		scpError(ch, 1, c.Path+": name refused by policy")
		return 1
	}
	// A folder target keeps the incoming name; otherwise the target names the file.
	folder := c.Dir || target == "" || strings.HasSuffix(c.Path, "/")
	if !folder {
		if v, e := k.s.store.Stat(target); e == nil && v.Dir {
			folder = true
		}
	}
	if _, e = ch.Write([]byte{0}); e != nil {
		return 1
	}
	status := uint32(0)
	for {
		line, e := readSCPLine(br)
		if e == io.EOF {
			return status
		}
		if e != nil {
			if k.ctx.Err() == nil && !errors.Is(e, io.ErrUnexpectedEOF) {
				scpError(ch, 2, "protocol error")
			}
			return 1
		}
		ctl, e := parseSCPControl(line)
		if e != nil {
			k.refuse("write", c.Path, "protocol-error", nil)
			scpError(ch, 2, "protocol error")
			return 1
		}
		switch ctl.Kind {
		case 'T':
			// Times are acknowledged and not applied: the drop box records its own receipt time.
			if _, e = ch.Write([]byte{0}); e != nil {
				return 1
			}
		case 'D', 'E':
			k.refuse("write", c.Path, "recursive-copy", nil)
			scpError(ch, 2, errSCPRecursive.Error())
			return 1
		case 1:
			status = 1
		case 2:
			return 1
		case 'C':
			name := ctl.Name
			if folder {
				if target != "" {
					name = target + "/" + ctl.Name
				}
			} else {
				name = target
			}
			ok, fatal := k.scpFile(ch, br, ctl, name)
			if fatal {
				return 1
			}
			if !ok {
				status = 1
			}
		}
	}
}

// scpFile receives one file announced by a C line. fatal means the stream can no longer be trusted
// to be in step and the command must end.
func (k *sshConn) scpFile(ch ssh.Channel, br *bufio.Reader, ctl scpControl, name string) (ok, fatal bool) {
	started := time.Now()
	r := k.base("write", name)
	defer k.finish(&r, started)
	if _, e := store.Name(name); e != nil {
		r.Reason = "name-policy"
		scpError(ch, 1, name+": name refused by policy")
		return false, false
	}
	upload, e := k.s.drop.Begin(k.peer.Addr(), name, ctl.Size)
	if e != nil {
		r.Reason = "upload-unavailable"
		text := "upload unavailable"
		if errors.Is(e, store.ErrTooLarge) || errors.Is(e, store.ErrSpace) {
			text = k.uploadOutcome(&r, e)
		}
		// The source skips the data of a file refused here, so the stream stays in step.
		scpError(ch, 1, name+": "+text)
		return false, false
	}
	defer upload.Close()
	if _, e = ch.Write([]byte{0}); e != nil {
		r.Result, r.Reason = "aborted", "transfer-failed"
		return false, true
	}
	h := sha256.New()
	n, e := copyUpload(k.s.progressWriter(upload, r), h, io.LimitReader(br, ctl.Size))
	r.Bytes, r.SHA256 = n, hex.EncodeToString(h.Sum(nil))
	if e == nil && n < ctl.Size {
		e = io.ErrUnexpectedEOF
	}
	if e != nil {
		text := k.uploadOutcome(&r, e)
		scpError(ch, 2, name+": "+text)
		return false, true
	}
	// The source ends each file with its own status: zero when it read the whole file.
	if e = scpAck(br); e != nil {
		r.Result, r.Reason = "aborted", "peer-error"
		if k.ctx.Err() != nil {
			r.Reason = "session-ended"
		}
		// A warning means the source could not read that file; the next line is still in step.
		var pe *scpPeerError
		return false, !errors.As(e, &pe) || pe.level != 1
	}
	if e = k.ctx.Err(); e == nil {
		var receipt store.Receipt
		if receipt, e = upload.Commit(n, r.SHA256); e == nil {
			stored(&r, receipt)
		}
	}
	if e != nil {
		scpError(ch, 1, name+": "+k.uploadOutcome(&r, e))
		return false, k.ctx.Err() != nil
	}
	r.Result = "complete"
	if _, e = ch.Write([]byte{0}); e != nil {
		return true, true
	}
	return true, false
}
