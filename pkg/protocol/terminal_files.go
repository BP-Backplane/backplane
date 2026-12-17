package protocol

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
)

// ExecTargetType identifies where terminal commands and file operations execute.
type ExecTargetType string

const (
	TargetHost   ExecTargetType = "host"
	TargetLXC    ExecTargetType = "lxc"
	TargetDocker ExecTargetType = "docker"
)

// ExecTarget describes one selectable execution context on a node (host, LXC container, or Docker/Podman container).
type ExecTarget struct {
	Type    ExecTargetType `json:"type"`
	ID      string         `json:"id"`
	Name    string         `json:"name"`
	Engine  string         `json:"engine"` // "host", "pve-lxc", "lxc", "docker", "podman"
	Status  string         `json:"status"` // "running", "stopped", etc.
	PID     int            `json:"pid,omitempty"`
	OS      string         `json:"os,omitempty"`
	IP      string         `json:"ip,omitempty"`
	Image   string         `json:"image,omitempty"`
	Default bool           `json:"default,omitempty"`
}

// TerminalOpenRequest initiates an interactive PTY stream on an agent over Yamux.
type TerminalOpenRequest struct {
	TargetType ExecTargetType `json:"target_type"`
	TargetID   string         `json:"target_id,omitempty"`
	Cols       int            `json:"cols"`
	Rows       int            `json:"rows"`
	Shell      string         `json:"shell,omitempty"`
}

// Binary sub-frame tags used inside a live terminal Yamux stream (1-byte tag + 4-byte uint32 BE len + payload).
const (
	TermMsgData   byte = 0x01
	TermMsgResize byte = 0x02
	TermMsgError  byte = 0x03
)

// WriteTerminalPacket writes one length-prefixed binary packet to a terminal stream.
func WriteTerminalPacket(w io.Writer, tag byte, payload []byte) error {
	if len(payload) > MaxFrameSize {
		return fmt.Errorf("terminal packet too large: %d", len(payload))
	}
	pkt := make([]byte, 5+len(payload))
	pkt[0] = tag
	binary.BigEndian.PutUint32(pkt[1:5], uint32(len(payload)))
	copy(pkt[5:], payload)
	_, err := w.Write(pkt)
	return err
}

// ReadTerminalPacket reads one length-prefixed binary packet from a terminal stream.
func ReadTerminalPacket(r io.Reader) (byte, []byte, error) {
	var hdr [5]byte
	if _, err := io.ReadFull(r, hdr[:]); err != nil {
		return 0, nil, err
	}
	tag := hdr[0]
	n := binary.BigEndian.Uint32(hdr[1:5])
	if n > MaxFrameSize {
		return 0, nil, fmt.Errorf("terminal packet size %d exceeds limit", n)
	}
	if n == 0 {
		return tag, nil, nil
	}
	buf := make([]byte, n)
	if _, err := io.ReadFull(r, buf); err != nil {
		return 0, nil, err
	}
	return tag, buf, nil
}

// WriteTerminalResize sends a 4-byte BE (cols, rows) resize notification inside a terminal stream.
func WriteTerminalResize(w io.Writer, cols, rows int) error {
	if cols < 1 {
		cols = 80
	}
	if rows < 1 {
		rows = 24
	}
	var payload [4]byte
	binary.BigEndian.PutUint16(payload[0:2], uint16(cols))
	binary.BigEndian.PutUint16(payload[2:4], uint16(rows))
	return WriteTerminalPacket(w, TermMsgResize, payload[:])
}

// FileEntry describes a directory entry inside a host or container filesystem.
type FileEntry struct {
	Name        string `json:"name"`
	Path        string `json:"path"`
	Size        int64  `json:"size"`
	Mode        string `json:"mode"`
	ModeOctal   string `json:"mode_octal"`
	WinAttrs    string `json:"win_attrs,omitempty"`
	ModTimeUnix int64  `json:"mod_time_unix"`
	IsDir       bool   `json:"is_dir"`
	IsSymlink   bool   `json:"is_symlink,omitempty"`
	LinkTarget  string `json:"link_target,omitempty"`
	Owner       string `json:"owner,omitempty"`
	Group       string `json:"group,omitempty"`
}

// FileListResult is returned by `fs_list`.
type FileListResult struct {
	TargetType ExecTargetType `json:"target_type"`
	TargetID   string         `json:"target_id,omitempty"`
	Path       string         `json:"path"`
	Parent     string         `json:"parent,omitempty"`
	Separator  string         `json:"separator"`
	PermModel  string         `json:"perm_model,omitempty"` // "unix" or "windows"
	Roots      []string       `json:"roots,omitempty"`
	Entries    []FileEntry    `json:"entries"`
}

// FileReadResult is returned by `fs_read`.
type FileReadResult struct {
	Path      string `json:"path"`
	Size      int64  `json:"size"`
	ModeOctal string `json:"mode_octal,omitempty"`
	Content   string `json:"content"`
	IsBinary  bool   `json:"is_binary"`
	Truncated bool   `json:"truncated,omitempty"`
}

// FileStreamRequest initiates streaming download or unlimited-size chunked upload over Yamux.
type FileStreamRequest struct {
	TargetType ExecTargetType `json:"target_type"`
	TargetID   string         `json:"target_id,omitempty"`
	Path       string         `json:"path"`
	Size       int64          `json:"size,omitempty"`
	Overwrite  bool           `json:"overwrite,omitempty"`
}

// FileStreamMeta is sent back in FrameAck payload at the start of a download stream.
type FileStreamMeta struct {
	Name        string `json:"name"`
	Size        int64  `json:"size"`
	ModTimeUnix int64  `json:"mod_time_unix,omitempty"`
}

// StreamChunkSize defines the maximum chunk length used by chunked unlimited file uploads.
const StreamChunkSize = 256 * 1024

// ErrStreamEnd is the explicit sentinel returned by ReadStreamChunk when the
// sender writes the 0-length end-of-stream marker. It is deliberately distinct
// from io.EOF so callers can tell a confirmed completion apart from a
// premature transport disconnect (which surfaces as io.EOF on the header read
// and must be treated as a failed transfer).
var ErrStreamEnd = errors.New("stream end sentinel")

// WriteStreamChunk writes a 4-byte length-prefixed binary chunk (n=0 signals the end-of-stream sentinel).
func WriteStreamChunk(w io.Writer, data []byte) error {
	var hdr [4]byte
	binary.BigEndian.PutUint32(hdr[:], uint32(len(data)))
	if _, err := w.Write(hdr[:]); err != nil {
		return err
	}
	if len(data) == 0 {
		return nil
	}
	_, err := w.Write(data)
	return err
}

// ReadStreamChunk reads a 4-byte length-prefixed binary chunk into buf (growing if needed, max StreamChunkSize*4).
// Returns ErrStreamEnd on the explicit 0-length end sentinel; io.EOF on a transport
// disconnect before the next chunk header; io.ErrUnexpectedEOF on a truncated chunk body.
func ReadStreamChunk(r io.Reader, scratch []byte) ([]byte, error) {
	var hdr [4]byte
	if _, err := io.ReadFull(r, hdr[:]); err != nil {
		return nil, err
	}
	n := int(binary.BigEndian.Uint32(hdr[:]))
	if n == 0 {
		return nil, ErrStreamEnd
	}
	if n > MaxFrameSize {
		return nil, fmt.Errorf("stream chunk %d exceeds max frame", n)
	}
	if cap(scratch) < n {
		scratch = make([]byte, n)
	} else {
		scratch = scratch[:n]
	}
	if _, err := io.ReadFull(r, scratch); err != nil {
		if err == io.EOF {
			err = io.ErrUnexpectedEOF
		}
		return nil, err
	}
	return scratch, nil
}

// WindowsFileAttributes captures standard DOS/NTFS file attribute flags.
type WindowsFileAttributes struct {
	ReadOnly bool `json:"readonly"`
	Hidden   bool `json:"hidden"`
	System   bool `json:"system"`
	Archive  bool `json:"archive"`
}

// WindowsACE represents one Discretionary Access Control Entry (DACL rule) on NTFS.
type WindowsACE struct {
	Principal   string `json:"principal"`             // e.g. "BUILTIN\\Administrators" or SID
	SID         string `json:"sid,omitempty"`         // e.g. "S-1-5-32-544"
	Type        string `json:"type"`                  // "allow" or "deny"
	Rights      string `json:"rights"`                // "full" | "modify" | "read_exec" | "read" | "write" | "custom"
	Mask        uint32 `json:"mask,omitempty"`        // raw Win32 ACCESS_MASK
	Inherited   bool   `json:"inherited"`             // INHERITED_ACE from parent
	Inheritance string `json:"inheritance,omitempty"` // "this_only" | "subfolders_files" | "subfolders" | "files"
}

// WindowsFileSecurity describes the NTFS owner, DACL inheritance, rules, and attributes for a Windows path.
type WindowsFileSecurity struct {
	Path           string                `json:"path"`
	IsDir          bool                  `json:"is_dir"`
	FileSystem     string                `json:"filesystem,omitempty"`
	SupportsACL    bool                  `json:"supports_acl"`
	ReadOnlyVolume bool                  `json:"read_only_volume,omitempty"`
	Owner          string                `json:"owner"`
	Group          string                `json:"group,omitempty"`
	InheritACL     bool                  `json:"inherit_acl"`
	Attributes     WindowsFileAttributes `json:"attributes"`
	Entries        []WindowsACE          `json:"entries"`
}
