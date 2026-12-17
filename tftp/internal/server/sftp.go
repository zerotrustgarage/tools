package server

import (
	"bufio"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"hash"
	"io"
	"os"
	"strconv"
	"strings"
	"time"

	"golang.org/x/crypto/ssh"

	"github.com/zerotrustgarage/tools/tftp/internal/audit"
	"github.com/zerotrustgarage/tools/tftp/internal/ftpwire"
	"github.com/zerotrustgarage/tools/tftp/internal/store"
)

// SFTP version 3 (draft-ietf-secsh-filexfer-02), a deliberate subset: sign-in has already happened
// in SSH, so the subsystem reads files from the served root, lists folders, and writes new files
// into the drop box. Nothing is ever changed, renamed or deleted.

// Packet types and status codes (draft-ietf-secsh-filexfer-02 sections 3 and 7).
const (
	sftpInit     = 1
	sftpVersion  = 2
	sftpOpen     = 3
	sftpClose    = 4
	sftpRead     = 5
	sftpWrite    = 6
	sftpLstat    = 7
	sftpFstat    = 8
	sftpSetstat  = 9
	sftpFsetstat = 10
	sftpOpendir  = 11
	sftpReaddir  = 12
	sftpRemove   = 13
	sftpMkdir    = 14
	sftpRmdir    = 15
	sftpRealpath = 16
	sftpStat     = 17
	sftpRename   = 18
	sftpReadlink = 19
	sftpSymlink  = 20
	sftpStatus   = 101
	sftpHandle   = 102
	sftpData     = 103
	sftpName     = 104
	sftpAttrs    = 105
	sftpExtended = 200

	sftpOK               = 0
	sftpEOF              = 1
	sftpNoSuchFile       = 2
	sftpPermissionDenied = 3
	sftpFailure          = 4
	sftpBadMessage       = 5
	sftpOpUnsupported    = 8

	sftpFlagRead   = 0x01
	sftpFlagWrite  = 0x02
	sftpFlagAppend = 0x04
	sftpFlagCreat  = 0x08
	sftpFlagTrunc  = 0x10
	sftpFlagExcl   = 0x20

	sftpAttrSize        = 0x01
	sftpAttrUIDGID      = 0x02
	sftpAttrPermissions = 0x04
	sftpAttrACModTime   = 0x08
	sftpAttrExtended    = 0x80000000
)

// SFTP limits (principle 5).
const (
	sftpMaxData    = 256 << 10          // largest WRITE payload accepted
	sftpMaxPacket  = sftpMaxData + 1024 // payload plus header; anything larger closes the channel
	sftpMaxRead    = 64 << 10           // largest DATA reply
	sftpMaxHandles = 16                 // open files and folders per channel
	// Each open upload reserves the drop box's per-upload cap until it is closed, so a channel may hold
	// only two, and one that receives no WRITE for a minute is discarded (design section 19).
	sftpMaxWrites  = 2
	sftpDirBatch   = 64  // entries per READDIR reply
	sftpMaxHandle  = 256 // longest handle string the protocol allows
	sftpNotAllowed = "Not permitted: uploads go to a private drop box and nothing is changed or deleted."
)

// fileAttrs is the version 3 ATTRS structure. Extended pairs are skipped.
type fileAttrs struct {
	Flags        uint32
	Size         uint64
	UID, GID     uint32
	Permissions  uint32
	Atime, Mtime uint32
}

// sftpPacket is one decoded client request.
type sftpPacket struct {
	Type   byte
	ID     uint32
	Path   string // file name, path, handle, or RENAME and SYMLINK's first path
	Target string // RENAME and SYMLINK's second path; EXTENDED's request name
	Flags  uint32 // OPEN pflags; INIT version
	Attrs  fileAttrs
	Offset uint64
	Length uint32
	Data   []byte
}

var errSFTPBadPacket = errors.New("malformed sftp packet")

// sftpReader decodes the fields of one packet; any short read marks it bad.
type sftpReader struct {
	b   []byte
	bad bool
}

func (r *sftpReader) u32() uint32 {
	if len(r.b) < 4 {
		r.bad = true
		return 0
	}
	v := binary.BigEndian.Uint32(r.b)
	r.b = r.b[4:]
	return v
}

func (r *sftpReader) u64() uint64 {
	if len(r.b) < 8 {
		r.bad = true
		return 0
	}
	v := binary.BigEndian.Uint64(r.b)
	r.b = r.b[8:]
	return v
}

func (r *sftpReader) bytes() []byte {
	n := r.u32()
	if r.bad || uint64(n) > uint64(len(r.b)) {
		r.bad = true
		return nil
	}
	v := r.b[:n]
	r.b = r.b[n:]
	return v
}

func (r *sftpReader) str() string { return string(r.bytes()) }

func (r *sftpReader) attrs() fileAttrs {
	var a fileAttrs
	a.Flags = r.u32()
	if a.Flags&sftpAttrSize != 0 {
		a.Size = r.u64()
	}
	if a.Flags&sftpAttrUIDGID != 0 {
		a.UID, a.GID = r.u32(), r.u32()
	}
	if a.Flags&sftpAttrPermissions != 0 {
		a.Permissions = r.u32()
	}
	if a.Flags&sftpAttrACModTime != 0 {
		a.Atime, a.Mtime = r.u32(), r.u32()
	}
	if a.Flags&sftpAttrExtended != 0 {
		// Each pair takes at least eight bytes, which bounds the loop by the packet length.
		for n := r.u32(); n > 0 && !r.bad; n-- {
			r.bytes()
			r.bytes()
		}
	}
	return a
}

// decodeSFTP decodes one packet body (the bytes after the length field). An unknown type decodes
// without error so the caller can answer it with SSH_FX_OP_UNSUPPORTED; ID is set whenever present,
// so a malformed request can still be answered with SSH_FX_BAD_MESSAGE.
func decodeSFTP(b []byte) (sftpPacket, error) {
	var p sftpPacket
	if len(b) == 0 {
		return p, errSFTPBadPacket
	}
	p.Type = b[0]
	r := &sftpReader{b: b[1:]}
	if p.Type == sftpInit {
		// Version 3 clients may append extension pairs; none are supported, so they are ignored.
		p.Flags = r.u32()
		if r.bad {
			return p, errSFTPBadPacket
		}
		return p, nil
	}
	p.ID = r.u32()
	if r.bad {
		return p, errSFTPBadPacket
	}
	switch p.Type {
	case sftpOpen:
		p.Path, p.Flags, p.Attrs = r.str(), r.u32(), r.attrs()
	case sftpClose, sftpFstat, sftpReaddir, sftpRealpath, sftpStat, sftpLstat, sftpOpendir, sftpRemove, sftpRmdir, sftpReadlink:
		p.Path = r.str()
	case sftpRead:
		p.Path, p.Offset, p.Length = r.str(), r.u64(), r.u32()
	case sftpWrite:
		p.Path, p.Offset, p.Data = r.str(), r.u64(), r.bytes()
	case sftpSetstat, sftpFsetstat, sftpMkdir:
		p.Path, p.Attrs = r.str(), r.attrs()
	case sftpRename, sftpSymlink:
		p.Path, p.Target = r.str(), r.str()
	case sftpExtended:
		p.Target = r.str()
		r.b = nil // request-specific data is not used
	default:
		return p, nil
	}
	if r.bad || len(r.b) != 0 {
		return p, errSFTPBadPacket
	}
	return p, nil
}

var errSFTPTooLarge = errors.New("sftp packet too large")

// readSFTPPacket reads one length-prefixed packet into buf, which must hold sftpMaxPacket bytes.
func readSFTPPacket(r io.Reader, buf []byte) ([]byte, error) {
	var l [4]byte
	if _, e := io.ReadFull(r, l[:]); e != nil {
		return nil, e
	}
	n := binary.BigEndian.Uint32(l[:])
	if n == 0 || n > sftpMaxPacket {
		return nil, errSFTPTooLarge
	}
	if _, e := io.ReadFull(r, buf[:n]); e != nil {
		if e == io.EOF {
			e = io.ErrUnexpectedEOF
		}
		return nil, e
	}
	return buf[:n], nil
}

// sftpOut builds one reply packet; send fills in the length.
type sftpOut []byte

func newSFTPOut(t byte, id uint32) sftpOut {
	b := sftpOut{0, 0, 0, 0, t}
	return b.u32(id)
}
func (b sftpOut) u32(v uint32) sftpOut   { return binary.BigEndian.AppendUint32(b, v) }
func (b sftpOut) u64(v uint64) sftpOut   { return binary.BigEndian.AppendUint64(b, v) }
func (b sftpOut) str(s string) sftpOut   { return append(b.u32(uint32(len(s))), s...) }
func (b sftpOut) bytes(s []byte) sftpOut { return append(b.u32(uint32(len(s))), s...) }
func (b sftpOut) attrs(a fileAttrs) sftpOut {
	b = b.u32(a.Flags)
	if a.Flags&sftpAttrSize != 0 {
		b = b.u64(a.Size)
	}
	if a.Flags&sftpAttrUIDGID != 0 {
		b = b.u32(a.UID).u32(a.GID)
	}
	if a.Flags&sftpAttrPermissions != 0 {
		b = b.u32(a.Permissions)
	}
	if a.Flags&sftpAttrACModTime != 0 {
		b = b.u32(a.Atime).u32(a.Mtime)
	}
	if a.Flags&sftpAttrExtended != 0 {
		b = b.u32(0) // extended pairs are never kept, so none are sent
	}
	return b
}

// entryAttrs describes a served file or folder. Owners are left out; permissions are nominal, since
// every file is read-only to clients whatever its mode on disk.
func entryAttrs(v store.Entry) fileAttrs {
	a := fileAttrs{Flags: sftpAttrSize | sftpAttrPermissions | sftpAttrACModTime, Size: uint64(v.Size), Permissions: 0o100444}
	if v.Dir {
		a.Permissions, a.Size = 0o40555, 0
	}
	m := v.ModTime.Unix()
	if m < 0 || m > 1<<32-1 {
		m = 0
	}
	a.Atime, a.Mtime = uint32(m), uint32(m)
	return a
}

const (
	handleRead = iota + 1
	handleWrite
	handleDir
)

type openHandle struct {
	kind    int
	record  audit.Record
	started time.Time

	file     *os.File      // read
	upload   *store.Upload // write
	entries  []store.Entry // folder
	dir      store.Entry
	next     int
	progress io.Writer // read: counts bytes into progress events; write: the drop box upload
	hash     hash.Hash
	pos      int64     // read: end of the sequential run from offset 0; write: bytes written
	size     int64     // read: size when opened
	random   bool      // read: some read did not continue the sequential run
	failed   error     // write: the upload can no longer be committed
	active   time.Time // write: when the handle opened or last received a WRITE
}

type sftpSession struct {
	k       *sshConn
	ch      ssh.Channel
	handles map[string]*openHandle
	counter uint64
	now     time.Time
}

// sftp serves the subsystem until the client closes the channel and returns the exit status.
func (k *sshConn) sftp(ch ssh.Channel) uint32 {
	v := &sftpSession{k: k, ch: ch, handles: map[string]*openHandle{}}
	defer v.closeAll()
	br := bufio.NewReaderSize(ch, 64<<10)
	buf := make([]byte, sftpMaxPacket)
	inited := false
	for {
		b, e := readSFTPPacket(br, buf)
		if e == io.EOF {
			return 0
		}
		if e != nil {
			if errors.Is(e, errSFTPTooLarge) {
				k.refuse("command", "sftp", "packet-too-large", nil)
			}
			return 1
		}
		p, e := decodeSFTP(b)
		if !inited {
			// INIT must come first, and only once.
			if e != nil || p.Type != sftpInit {
				k.refuse("command", "sftp", "protocol-error", nil)
				return 1
			}
			inited = true
			out := sftpOut{0, 0, 0, 0, sftpVersion}.u32(3)
			if v.send(out) != nil {
				return 1
			}
			continue
		}
		if e != nil {
			if p.Type == 0 || p.Type == sftpInit {
				return 1
			}
			e = v.status(p.ID, sftpBadMessage, "Malformed request.")
		} else {
			e = v.handle(p)
		}
		if e != nil {
			return 1
		}
	}
}

func (v *sftpSession) send(b sftpOut) error {
	binary.BigEndian.PutUint32(b, uint32(len(b)-4))
	_, e := v.ch.Write(b)
	return e
}

func (v *sftpSession) status(id, code uint32, text string) error {
	return v.send(newSFTPOut(sftpStatus, id).u32(code).str(text).str("en"))
}

// handle answers one request; a returned error means the channel failed.
func (v *sftpSession) handle(p sftpPacket) error {
	v.sweep(time.Now())
	switch p.Type {
	case sftpRealpath:
		name, e := virtualPath(p.Path)
		if e != nil {
			v.k.refuse("stat", ftpwire.Printable(p.Path), "name-policy", nil)
			return v.status(p.ID, sftpNoSuchFile, "No such file.")
		}
		return v.send(newSFTPOut(sftpName, p.ID).u32(1).str("/" + name).str("/" + name).attrs(fileAttrs{}))
	case sftpStat, sftpLstat:
		name, e := virtualPath(p.Path)
		var entry store.Entry
		if e == nil {
			entry, e = v.k.s.store.Stat(name)
		}
		if e != nil {
			// A refused lookup may be probing names, so it is audited like a refused HTTPS HEAD.
			v.k.refuse("stat", ftpwire.Printable(p.Path), "not-found", nil)
			return v.status(p.ID, sftpNoSuchFile, "No such file.")
		}
		return v.send(newSFTPOut(sftpAttrs, p.ID).attrs(entryAttrs(entry)))
	case sftpFstat:
		h := v.handles[p.Path]
		if h == nil {
			return v.status(p.ID, sftpFailure, "Invalid handle.")
		}
		var a fileAttrs
		switch h.kind {
		case handleRead:
			info, e := h.file.Stat()
			if e != nil {
				return v.status(p.ID, sftpFailure, "File unavailable.")
			}
			a = entryAttrs(store.Entry{Size: info.Size(), ModTime: info.ModTime()})
		case handleWrite:
			a = fileAttrs{Flags: sftpAttrSize | sftpAttrPermissions, Size: uint64(h.pos), Permissions: 0o100600}
		default:
			a = entryAttrs(h.dir)
		}
		return v.send(newSFTPOut(sftpAttrs, p.ID).attrs(a))
	case sftpOpendir:
		return v.opendir(p)
	case sftpReaddir:
		return v.readdir(p)
	case sftpOpen:
		if p.Flags&sftpFlagWrite != 0 {
			return v.openWrite(p)
		}
		return v.openRead(p)
	case sftpRead:
		return v.read(p)
	case sftpWrite:
		return v.write(p)
	case sftpClose:
		return v.close(p)
	case sftpSetstat, sftpFsetstat, sftpRemove, sftpRename, sftpMkdir, sftpRmdir, sftpReadlink, sftpSymlink:
		var options map[string]string
		if p.Type != sftpFsetstat {
			options = map[string]string{"path": printable(p.Path, 200)}
		}
		v.k.refuse("command", sftpOpName(p.Type), "not-permitted", options)
		return v.status(p.ID, sftpPermissionDenied, sftpNotAllowed)
	}
	name := sftpOpName(p.Type)
	if p.Type == sftpExtended {
		name += " " + printable(p.Target, 64)
	}
	v.k.refuse("command", name, "unsupported", nil)
	return v.status(p.ID, sftpOpUnsupported, "Operation not supported.")
}

func sftpOpName(t byte) string {
	names := map[byte]string{sftpSetstat: "SETSTAT", sftpFsetstat: "FSETSTAT", sftpRemove: "REMOVE", sftpRename: "RENAME", sftpMkdir: "MKDIR", sftpRmdir: "RMDIR", sftpReadlink: "READLINK", sftpSymlink: "SYMLINK", sftpExtended: "EXTENDED"}
	if n, ok := names[t]; ok {
		return n
	}
	return "TYPE " + strconv.Itoa(int(t))
}

// add registers a handle, or reports that the limit is reached.
func (v *sftpSession) add(h *openHandle) (string, bool) {
	if len(v.handles) >= sftpMaxHandles {
		return "", false
	}
	v.counter++
	id := strconv.FormatUint(v.counter, 10)
	v.handles[id] = h
	return id, true
}

func (v *sftpSession) opendir(p sftpPacket) error {
	started := time.Now()
	r := v.k.base("list", p.Path)
	name, e := virtualPath(p.Path)
	if e != nil {
		r.Reason = "name-policy"
		v.k.finish(&r, started)
		return v.status(p.ID, sftpNoSuchFile, "Name refused by policy.")
	}
	r.Name = "/" + name
	dir, e := v.k.s.store.Stat(name)
	if e != nil || !dir.Dir {
		r.Reason = "not-found"
		v.k.finish(&r, started)
		return v.status(p.ID, sftpNoSuchFile, "No such folder.")
	}
	entries, e := v.k.s.store.List(name)
	if e != nil {
		r.Reason = "access-denied"
		v.k.finish(&r, started)
		return v.status(p.ID, sftpPermissionDenied, "Folder unavailable.")
	}
	id, ok := v.add(&openHandle{kind: handleDir, entries: entries, dir: dir})
	if !ok {
		r.Reason = "too-many-handles"
		v.k.finish(&r, started)
		return v.status(p.ID, sftpFailure, "Too many open handles.")
	}
	r.Result = "complete"
	r.Options = map[string]string{"entries": strconv.Itoa(len(entries))}
	v.k.finish(&r, started)
	return v.send(newSFTPOut(sftpHandle, p.ID).str(id))
}

func (v *sftpSession) readdir(p sftpPacket) error {
	h := v.handles[p.Path]
	if h == nil || h.kind != handleDir {
		return v.status(p.ID, sftpFailure, "Invalid handle.")
	}
	if h.next >= len(h.entries) {
		return v.status(p.ID, sftpEOF, "End of folder.")
	}
	batch := h.entries[h.next:min(h.next+sftpDirBatch, len(h.entries))]
	h.next += len(batch)
	now := time.Now()
	out := newSFTPOut(sftpName, p.ID).u32(uint32(len(batch)))
	for _, e := range batch {
		long := strings.TrimRight(ftpwire.ListLine(e.Name, e.Dir, e.Size, e.ModTime, now), "\r\n")
		out = out.str(e.Name).str(long).attrs(entryAttrs(e))
	}
	return v.send(out)
}

func (v *sftpSession) openRead(p sftpPacket) error {
	started := time.Now()
	r := v.k.base("read", p.Path)
	refuse := func(code uint32, text string) error {
		v.k.finish(&r, started)
		return v.status(p.ID, code, text)
	}
	if p.Flags&^sftpFlagRead != 0 || p.Flags&sftpFlagRead == 0 {
		r.Reason = "not-permitted"
		return refuse(sftpPermissionDenied, sftpNotAllowed)
	}
	if len(v.handles) >= sftpMaxHandles {
		r.Reason = "too-many-handles"
		return refuse(sftpFailure, "Too many open handles.")
	}
	name, mapped, file, reason := v.k.openServed(p.Path)
	if name != "" {
		r.Name = name
	}
	if mapped != name {
		r.MappedName = mapped
	}
	switch reason {
	case "":
	case "not-found":
		r.Reason = reason
		return refuse(sftpNoSuchFile, "No such file.")
	case "is-a-folder":
		r.Reason = reason
		return refuse(sftpFailure, "Is a folder.")
	default:
		r.Reason = reason
		return refuse(sftpPermissionDenied, "File unavailable: "+reason+".")
	}
	info, e := file.Stat()
	if e != nil {
		file.Close()
		r.Reason = "access-denied"
		return refuse(sftpPermissionDenied, "File unavailable.")
	}
	h := &openHandle{kind: handleRead, record: r, started: started, file: file, hash: sha256.New(), size: info.Size()}
	h.progress = v.k.s.progressWriter(io.Discard, r)
	id, _ := v.add(h)
	return v.send(newSFTPOut(sftpHandle, p.ID).str(id))
}

// read serves any offset, since the store hands out regular files that support ReadAt. The digest
// covers the file only while reads continue one sequential run from offset 0.
func (v *sftpSession) read(p sftpPacket) error {
	h := v.handles[p.Path]
	if h == nil || h.kind != handleRead {
		return v.status(p.ID, sftpFailure, "Invalid handle.")
	}
	if p.Offset > 1<<62 {
		return v.status(p.ID, sftpEOF, "End of file.")
	}
	n := min(p.Length, sftpMaxRead)
	out := newSFTPOut(sftpData, p.ID).u32(0)
	head := len(out)
	out = append(out, make([]byte, n)...)
	got, e := h.file.ReadAt(out[head:], int64(p.Offset))
	if got == 0 {
		if e == io.EOF || e == nil {
			return v.status(p.ID, sftpEOF, "End of file.")
		}
		return v.status(p.ID, sftpFailure, "Read failed.")
	}
	data := out[head : head+got]
	if int64(p.Offset) == h.pos && !h.random {
		h.hash.Write(data)
		h.pos += int64(got)
	} else {
		h.random = true
	}
	h.progress.Write(data)
	h.record.Bytes += int64(got)
	out = out[:head+got]
	binary.BigEndian.PutUint32(out[head-4:], uint32(got))
	return v.send(out)
}

func (v *sftpSession) openWrite(p sftpPacket) error {
	started := time.Now()
	r := v.k.base("write", p.Path)
	refuse := func(code uint32, text string) error {
		v.k.finish(&r, started)
		return v.status(p.ID, code, text)
	}
	if v.k.s.drop == nil {
		r.Reason = "write-disabled"
		return refuse(sftpPermissionDenied, "Uploads are not enabled for this session.")
	}
	// New files only: write and create, optionally truncate or exclusive; never read, append or
	// open an existing file for change.
	if p.Flags&(sftpFlagRead|sftpFlagAppend) != 0 || p.Flags&sftpFlagCreat == 0 {
		r.Reason = "not-permitted"
		return refuse(sftpPermissionDenied, sftpNotAllowed)
	}
	name, e := virtualPath(p.Path)
	if e != nil || name == "" {
		r.Reason = "name-policy"
		return refuse(sftpPermissionDenied, "Name refused by policy.")
	}
	r.Name = name
	if len(v.handles) >= sftpMaxHandles {
		r.Reason = "too-many-handles"
		return refuse(sftpFailure, "Too many open handles.")
	}
	if v.writes() >= sftpMaxWrites {
		r.Reason = "too-many-uploads"
		return refuse(sftpFailure, "Close an upload before starting another.")
	}
	upload, e := v.k.s.drop.Begin(v.k.peer.Addr(), name, -1)
	if e != nil {
		r.Reason = "upload-unavailable"
		if errors.Is(e, store.ErrSpace) {
			r.Reason = "disk-space-floor"
		}
		return refuse(sftpFailure, "Upload unavailable: "+r.Reason+".")
	}
	h := &openHandle{kind: handleWrite, record: r, started: started, upload: upload, hash: sha256.New(), active: time.Now()}
	h.progress = v.k.s.progressWriter(upload, r)
	id, _ := v.add(h)
	return v.send(newSFTPOut(sftpHandle, p.ID).str(id))
}

// write accepts only sequential writes, which is what every common client sends, so the drop box
// file and its digest are built in one pass.
func (v *sftpSession) write(p sftpPacket) error {
	h := v.handles[p.Path]
	if h == nil || h.kind != handleWrite {
		return v.status(p.ID, sftpFailure, "Invalid handle.")
	}
	if h.failed != nil {
		return v.status(p.ID, sftpFailure, "Upload already failed.")
	}
	if p.Offset != uint64(h.pos) {
		h.failed = errSFTPOutOfOrder
		return v.status(p.ID, sftpFailure, "out-of-order writes are not supported")
	}
	h.active = time.Now()
	n, e := h.progress.Write(p.Data)
	h.hash.Write(p.Data[:n])
	h.pos += int64(n)
	if e == nil && n < len(p.Data) {
		e = io.ErrShortWrite
	}
	if e != nil {
		h.failed = e
		var probe audit.Record
		return v.status(p.ID, sftpFailure, upperFirst(v.k.uploadOutcome(&probe, e))+".")
	}
	return v.send(newSFTPOut(sftpStatus, p.ID).u32(sftpOK).str("").str("en"))
}

var errSFTPOutOfOrder = errors.New("out-of-order write")

func upperFirst(s string) string {
	if s == "" {
		return s
	}
	return strings.ToUpper(s[:1]) + s[1:]
}

func (v *sftpSession) close(p sftpPacket) error {
	h := v.handles[p.Path]
	if h == nil {
		return v.status(p.ID, sftpFailure, "Invalid handle.")
	}
	delete(v.handles, p.Path)
	if h.kind != handleWrite {
		v.finishHandle(h, "")
		return v.status(p.ID, sftpOK, "")
	}
	if e := v.finishHandle(h, ""); e != nil {
		return v.status(p.ID, sftpFailure, upperFirst(e.Error())+".")
	}
	return v.status(p.ID, sftpOK, "")
}

// finishHandle releases a handle and writes its audit record. lost is the reason when the client
// never closed it. For an upload it commits the file and returns why it could not.
func (v *sftpSession) finishHandle(h *openHandle, lost string) error {
	r := &h.record
	switch h.kind {
	case handleRead:
		h.file.Close()
		r.Result = "complete"
		if lost != "" {
			r.Result, r.Reason = "aborted", lost
		}
		if !h.random && h.pos == h.size {
			r.SHA256 = hex.EncodeToString(h.hash.Sum(nil))
		} else if !h.random && lost == "" {
			// Closed after reading only the start of the file: say so rather than complete.
			r.Result, r.Reason = "aborted", "partial-read"
			r.Options = map[string]string{"reads": "partial; no digest"}
		} else {
			r.Options = map[string]string{"reads": "partial or out of order; no digest"}
		}
	case handleWrite:
		defer h.upload.Close()
		r.Bytes, r.SHA256 = h.pos, hex.EncodeToString(h.hash.Sum(nil))
		var e error
		switch {
		case lost != "":
			r.Result, r.Reason = "aborted", lost
			e = errors.New(lost)
		case h.failed == errSFTPOutOfOrder:
			r.Result, r.Reason = "aborted", "out-of-order-write"
			e = h.failed
		case h.failed != nil:
			e = errors.New(v.k.uploadOutcome(r, h.failed))
		default:
			var receipt store.Receipt
			if receipt, e = h.upload.Commit(h.pos, r.SHA256); e == nil {
				stored(r, receipt)
				r.Result = "complete"
			} else {
				e = errors.New(v.k.uploadOutcome(r, e))
			}
		}
		v.k.finish(r, h.started)
		return e
	default:
		return nil
	}
	v.k.finish(r, h.started)
	return nil
}

// closeAll ends handles the client left open when the channel closed; uploads are discarded.
func (v *sftpSession) closeAll() {
	lost := "connection-lost"
	if v.k.ctx.Err() != nil {
		lost = "session-ended"
	}
	for id, h := range v.handles {
		delete(v.handles, id)
		v.finishHandle(h, lost)
	}
}

// sftpWriteIdle is how long an open upload may go without a WRITE; tests shorten it.
var sftpWriteIdle = time.Minute

// writes counts the channel's open uploads.
func (v *sftpSession) writes() int {
	n := 0
	for _, h := range v.handles {
		if h.kind == handleWrite {
			n++
		}
	}
	return n
}

// sweep discards uploads that have received no WRITE for sftpWriteIdle, releasing their drop box
// reservation. It runs before each request; a channel that sends nothing at all is closed by the
// connection's idle timeout, which discards its uploads too.
func (v *sftpSession) sweep(now time.Time) {
	for id, h := range v.handles {
		if h.kind == handleWrite && now.Sub(h.active) > sftpWriteIdle {
			delete(v.handles, id)
			v.finishHandle(h, "upload-idle")
		}
	}
}
