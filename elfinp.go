package main

// elfinp.go: parsers for ELF64 objects and GNU ar archives, the input
// half of the in-process linker (see linker.go for the plan). Adding
// real executable emission will consume these parsers; landing them
// first with unit tests leaves the pipeline untouched and safe.

import (
	"encoding/binary"
	"fmt"
	"os"
	"strings"
)

// ElfFile is a parsed ELF64 header + sections (enough for field reads).
type ElfFile struct {
	data      []byte
	ShOff     uint64 // section header table offset
	ShEntSize uint16
	ShNum     uint16
	ShStrndx  uint16
}

type ElfSection struct {
	Name      string
	Off       uint64
	Size      uint64
	Flags     uint64
	Align     uint64
	Type      uint32
	Index     int // section index (for symbol st_shndx cross-check)
}

func parseElf64(data []byte) (*ElfFile, error) {
	if len(data) < 64 {
		return nil, fmt.Errorf("short ELF (%d bytes)", len(data))
	}
	if data[0] != 0x7F || data[1] != 'E' || data[2] != 'L' || data[3] != 'F' {
		return nil, fmt.Errorf("not an ELF file")
	}
	// Class: 1=32-bit 2=64-bit; Data 1=LE 2=BE.
	if data[4] == 1 {
		return nil, fmt.Errorf("32-bit ELF unsupported")
	}
	if data[4] != 2 {
		return nil, fmt.Errorf("bad ELF class %d", data[4])
	}
	if data[5] == 2 {
		// Big-endian not handled (little-endian readers only).
		return nil, fmt.Errorf("big-endian ELF unsupported")
	}
	// e_shoff at 40, e_shentsize 58, e_shnum 60, e_shstrndx 62
	r := func(off uint64, w int) uint64 {
		switch w {
		case 8:
			return binary.LittleEndian.Uint64(data[int(off):])
		default:
			return uint64(binary.LittleEndian.Uint16(data[int(off):]))
		}
	}
	ef := &ElfFile{data: data}
	ef.ShOff = r(40, 8)
	ef.ShEntSize = uint16(r(58, 2))
	ef.ShNum = uint16(r(60, 2))
	ef.ShStrndx = uint16(r(62, 2))
	if ef.ShOff == 0 || ef.ShEntSize == 0 {
		return nil, fmt.Errorf("no section headers")
	}
	return ef, nil
}

// Sections splits the section header table; names resolved via shstrtab.
func (ef *ElfFile) Sections() ([]ElfSection, error) {
	data := ef.data
	shndrs := []struct {
		namOff, typ uint32
		flags, off, size, align uint64
	}{}
	for i := 0; i < int(ef.ShNum); i++ {
		o := ef.ShOff + uint64(i*int(ef.ShEntSize))
		if int(o)+int(ef.ShEntSize) > len(data) {
			return nil, fmt.Errorf("section header %d truncated", i)
		}
		shndrs = append(shndrs, struct{ namOff, typ uint32; flags, off, size, align uint64 }{
			namOff: binary.LittleEndian.Uint32(data[int(o):]),
			typ:    binary.LittleEndian.Uint32(data[int(o)+4:]),
			flags:  binary.LittleEndian.Uint64(data[int(o)+8:]),
			off:    binary.LittleEndian.Uint64(data[int(o)+24:]),
			size:   binary.LittleEndian.Uint64(data[int(o)+32:]),
			align:  binary.LittleEndian.Uint64(data[int(o)+48:]),
		})
	}
	var strtab []byte
	if int(ef.ShStrndx) < len(shndrs) {
		s := shndrs[ef.ShStrndx]
		if int(s.off)+int(s.size) <= len(data) {
			strtab = data[int(s.off) : int(s.off)+int(s.size)]
		}
	}
	secName := func(o uint32) string {
		if int(o) >= len(strtab) {
			return ""
		}
		end := int(o)
		for end < len(strtab) && strtab[end] != 0 {
			end++
		}
		return string(strtab[int(o):end])
	}
	out := make([]ElfSection, len(shndrs))
	for i, s := range shndrs {
		out[i] = ElfSection{Name: secName(s.namOff), Off: s.off, Size: s.size, Flags: s.flags, Type: s.typ, Align: s.align, Index: i}
	}
	return out, nil
}

// ExtractSection returns the raw bytes of the named section.
func (ef *ElfFile) ExtractSection(name string) ([]byte, error) {
	secs, err := ef.Sections()
	if err != nil {
		return nil, err
	}
	for _, s := range secs {
		if s.Name == name {
			if int(s.Off)+int(s.Size) > len(ef.data) {
				return nil, fmt.Errorf("section %s truncated", name)
			}
			return ef.data[int(s.Off) : int(s.Off)+int(s.Size)], nil
		}
	}
	return nil, fmt.Errorf("no section %s", name)
}

// Sym is one symbol table entry (name, defined location, binding).
type Sym struct {
	Name    string
	Section int
	Size    uint64
	Global  bool
}

const (
	SymBindingLocal = 0
	SymBindingGlobal = 1
	SymBindingWeak   = 2
)

// Symbols decodes .symtab (or .dynsym) entries by name.
func (ef *ElfFile) Symbols(name string) ([]Sym, error) {
	secs, err := ef.Sections()
	if err != nil {
		return nil, err
	}
	secByName := map[string]ElfSection{}
	for _, s := range secs {
		secByName[s.Name] = s
	}
	target, err := ef.ExtractSection(name)
	if err != nil {
		return nil, err
	}
	strSec, err := ef.ExtractSection(".strtab")
	if err != nil {
		strSec, err = ef.ExtractSection(".dynstr")
		if err != nil {
			return nil, err
		}
	}
	const entsz = 24 // Elf64_Sym: st_name(4) st_info(1) st_other(1) st_shndx(2) st_value(8) st_size(8)
	var out []Sym
	for off := 0; off+entsz <= len(target); off += entsz {
		sh := target[off:]
		namOff := binary.LittleEndian.Uint32(sh)
		info := sh[4]
		shndx := binary.LittleEndian.Uint16(sh[6:])
		sz := binary.LittleEndian.Uint64(sh[16:])
		// st_name -> strtab
		if int(namOff) >= len(strSec) {
			continue
		}
		end := int(namOff)
		for end < len(strSec) && strSec[end] != 0 {
			end++
		}
		name := string(strSec[int(namOff):end])
		if name == "" {
			continue
		}
		out = append(out, Sym{Name: name, Section: int(shndx), Size: sz, Global: (info>>4) == SymBindingGlobal})
		// local name: st_info hi nibble gives binding
	}
	return out, nil
}


// HasCommonSymbol reports whether the object defines a common symbol
// (st_shndx == SHN_COMMON, 0xFFF2) with one of the given names. GNU ld
// leaves an otherwise-undefined common symbol UND (the libc definition wins);
// ld.gold materializes it as a defined NULL slot, which silently breaks the
// stdio globals. The linker picks GNU ld for such objects.
func (ef *ElfFile) HasCommonSymbol(names ...string) bool {
	syms, err := ef.Symbols(".symtab")
	if err != nil {
		return false
	}
	want := make(map[string]bool, len(names))
	for _, n := range names {
		want[n] = true
	}
	for _, s := range syms {
		if s.Section == 0xFFF2 && want[s.Name] {
			return true
		}
	}
	return false
}

// ObjHasCommonStdio reads an ELF object and reports whether it carries a
// common stdout/stdin/stderr symbol. Read errors are treated as "no" (the
// GNU ld path is the safe default anyway).
func ObjHasCommonStdio(path string) bool {
	data, err := os.ReadFile(path)
	if err != nil {
		return false
	}
	ef, err := parseElf64(data)
	if err != nil {
		return false
	}
	return ef.HasCommonSymbol("stdout", "stdin", "stderr")
}

// --- GNU ar archive ---

// ArMember is one parse unit of a static archive.
type ArMember struct {
	Name    string        // member name (may include ./ or /offset)
	Payload []byte        // member bytes
	Symdef  bool          // "/" symbol table pseudo-member
}

// ParseAr reads a GNU ar archive (format: "!<arch>\n" +
// 60-byte member headers: name, mtime, uid, gid, mode, size, "\n").
// Name handling: "name/" (ends with /); "/1234" offsets table.
func ParseAr(path string) ([]ArMember, error) {
	blob, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	return ParseArBytes(blob)
}

// ParseArBytes parses an ar archive from bytes (why bytes: reused by
// pipeline that already holds bytes in memory, avoiding a disk round-trip).
func ParseArBytes(blob []byte) ([]ArMember, error) {
	if len(blob) < 8 || string(blob[:8]) != "!<arch>\n" {
		return nil, fmt.Errorf("not a GNU ar archive")
	}
	var members []ArMember
	off := 8
	var longNames []byte
	_ = longNames
	for off < len(blob) {
		if off+60 > len(blob) {
			return nil, fmt.Errorf("truncated ar header at %d", off)
		}
		h := blob[off : off+60]
		nameRaw := strings.TrimSpace(string(h[0:16]))
		sizeStr := strings.TrimSpace(string(h[48:56]))
		var size int
		if _, err := fmt.Sscanf(sizeStr, "%d", &size); err != nil {
			return nil, fmt.Errorf("bad ar member size %q", sizeStr)
		}
		payload := blob[off+60 : off+60+size]
		name := strings.TrimSuffix(nameRaw, "/")
		isSymdef := name == "/"
		members = append(members, ArMember{Name: name, Payload: payload, Symdef: isSymdef})
		// Long-name offsets: if name starts with "/" the real name is at
		// longNames[offset:]. Archives use "/\\n" table (odd but rare);
		// keep simple: most objectsars use short names.
		off += 60 + size
		if off%2 == 1 {
			off++
		}
	}
	return members, nil
}

// MemberIndex maps symbol name -> member that defines it (from "/\" pseudo-member).
func (m ArMember) SymbolIndex() (map[string]string, error) {
	if !m.Symdef {
		return nil, fmt.Errorf("not a symdef member")
	}
	out := map[string]string{}
	if len(m.Payload) < 4 {
		return nil, fmt.Errorf("bad symdef")
	}
	n := int(binary.BigEndian.Uint32(m.Payload))
	offs := make([]uint32, n) // byte offsets into archive
	strOff := 4 + 4*int(n)
	for i := 0; i < n && 4*i+4+4 <= len(m.Payload); i++ {
		offs[i] = binary.BigEndian.Uint32(m.Payload[4*i:])
	}
	p := strOff
	for i := 0; i < n && p < len(m.Payload); i++ {
		end := p
		for end < len(m.Payload) && m.Payload[end] != 0 {
			end++
		}
		out[string(m.Payload[p:end])] = fmt.Sprint(offs[i])
		p = end + 1
	}
	return out, nil
}
