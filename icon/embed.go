//go:build ignore

// Packs whatsuplite.ico into rsrc_windows_amd64.syso, which go build links into the exe, so Explorer, the
// taskbar and Start show the icon on the file itself. Run it from the repo's root after changing the icon:
//
//	go run icon/embed.go
package main

import (
	"bytes"
	"encoding/binary"
	"os"
)

const (
	rtIcon, rtGroupIcon = 3, 14
	english             = 0x409
)

func main() {
	ico, err := os.ReadFile("icon/whatsuplite.ico")
	if err != nil {
		panic(err)
	}
	le := binary.LittleEndian
	n := int(le.Uint16(ico[4:]))
	// The group lists the pictures the way the .ico does, with a resource number in place of the file offset.
	group := bytes.NewBuffer(append([]byte{}, ico[:6]...))
	var files [][]byte
	for i := range n {
		e := ico[6+16*i:]
		size, at := le.Uint32(e[8:]), le.Uint32(e[12:])
		files = append(files, ico[at:at+size])
		group.Write(e[:12])
		binary.Write(group, le, uint16(i+1))
	}
	files = append(files, group.Bytes())

	// A resource section is a tree of three levels (type, number, language), then one entry per file, then the files.
	const dir, item, entry, sub = 16, 8, 16, 0x80000000
	types := dir + 2*item
	icons, groups := types, types+dir+n*item
	langs := groups + dir + item
	entries := langs + (n+1)*(dir+item)
	data := entries + (n+1)*entry
	var s bytes.Buffer
	put := func(v ...uint32) { binary.Write(&s, le, v) }
	head := func(count int) { put(0, 0, 0); binary.Write(&s, le, []uint16{0, uint16(count)}) }
	head(2)
	put(rtIcon, uint32(icons)|sub, rtGroupIcon, uint32(groups)|sub)
	head(n)
	for i := range n {
		put(uint32(i+1), uint32(langs+i*(dir+item))|sub)
	}
	head(1)
	put(1, uint32(langs+n*(dir+item))|sub)
	for i := range n + 1 {
		head(1)
		put(english, uint32(entries+i*entry))
	}
	at := data
	var relocs bytes.Buffer // the linker turns each file's offset into its address
	for i, f := range files {
		binary.Write(&relocs, le, uint32(entries+i*entry))
		binary.Write(&relocs, le, uint32(0))
		binary.Write(&relocs, le, uint16(3)) // IMAGE_REL_AMD64_ADDR32NB
		put(uint32(at), uint32(len(f)), 0, 0)
		at += (len(f) + 7) &^ 7
	}
	for _, f := range files {
		s.Write(f)
		s.Write(make([]byte, (8-len(f)%8)%8))
	}

	var out bytes.Buffer
	w := func(v any) { binary.Write(&out, le, v) }
	const header = 20 + 40
	w([]uint16{0x8664, 1})
	w([]uint32{0, uint32(header + s.Len() + relocs.Len()), 1})
	w([]uint16{0, 0})
	out.WriteString(".rsrc\x00\x00\x00")
	w([]uint32{0, 0, uint32(s.Len()), header, uint32(header + s.Len()), 0})
	w([]uint16{uint16(n + 1), 0})
	w(uint32(0x40000040)) // initialized data, readable
	out.Write(s.Bytes())
	out.Write(relocs.Bytes())
	out.WriteString(".rsrc\x00\x00\x00")
	w(uint32(0))
	w([]uint16{1, 0})
	out.Write([]byte{3, 0})
	w(uint32(4)) // an empty string table
	if err := os.WriteFile("rsrc_windows_amd64.syso", out.Bytes(), 0o644); err != nil {
		panic(err)
	}
}
