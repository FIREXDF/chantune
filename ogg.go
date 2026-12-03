package main

import (
	"bufio"
	"bytes"
	"errors"
	"io"
)

// readOpus calls emit for each 20 ms Opus packet of an Ogg stream.
func readOpus(src io.Reader, emit func([]byte) error) error {
	r := bufio.NewReader(src)
	var packet []byte
	var header [27]byte
	for {
		if _, err := io.ReadFull(r, header[:]); err == io.EOF {
			return nil
		} else if err != nil {
			return err
		}
		if string(header[:4]) != "OggS" {
			return errors.New("flux non Ogg Opus : vérifier le transcodage opus de Navidrome")
		}
		table := make([]byte, header[26])
		if _, err := io.ReadFull(r, table); err != nil {
			return err
		}
		for _, size := range table {
			start := len(packet)
			if start > 1<<24 { // OpusTags can hold a cover, but not this big
				return errors.New("paquet Ogg trop gros")
			}
			packet = append(packet, make([]byte, size)...)
			if _, err := io.ReadFull(r, packet[start:]); err != nil {
				return err
			}
			if size == 255 {
				continue // packet goes on in next segment
			}
			p := packet
			packet = nil
			if len(p) == 0 || bytes.HasPrefix(p, []byte("OpusHead")) || bytes.HasPrefix(p, []byte("OpusTags")) {
				continue
			}
			if !is20ms(p[0]) {
				return errors.New("trames Opus différentes de 20 ms")
			}
			if err := emit(p); err != nil {
				return err
			}
		}
	}
}

// is20ms reads the Opus TOC byte (RFC 6716, 3.1): one single 20 ms frame.
func is20ms(toc byte) bool {
	if toc&3 != 0 {
		return false
	}
	switch c := toc >> 3; {
	case c < 12:
		return c%4 == 1
	case c < 16:
		return c%2 == 1
	default:
		return c%4 == 3
	}
}
