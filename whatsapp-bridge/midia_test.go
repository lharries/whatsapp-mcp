package main

import (
	"encoding/binary"
	"testing"
)

// paginaOgg monta uma página Ogg mínima com um pacote.
func paginaOgg(seq uint32, granule uint64, pacote []byte) []byte {
	p := make([]byte, 27)
	copy(p, "OggS")
	binary.LittleEndian.PutUint64(p[6:14], granule)
	binary.LittleEndian.PutUint32(p[18:22], seq)
	var segs []byte
	resto := len(pacote)
	for resto >= 255 {
		segs = append(segs, 255)
		resto -= 255
	}
	segs = append(segs, byte(resto))
	p[26] = byte(len(segs))
	p = append(p, segs...)
	return append(p, pacote...)
}

func oggDeTeste(segundos int) []byte {
	head := make([]byte, 19)
	copy(head, "OpusHead")
	head[8], head[9] = 1, 1
	binary.LittleEndian.PutUint16(head[10:12], 312)   // pre-skip
	binary.LittleEndian.PutUint32(head[12:16], 16000) // taxa do original (não entra na conta)
	var f []byte
	f = append(f, paginaOgg(0, 0, head)...)
	f = append(f, paginaOgg(1, 0, []byte("OpusTags"))...)
	f = append(f, paginaOgg(2, uint64(segundos*48000+312), make([]byte, 300))...)
	return f
}

func TestAnalyzeOggOpusValido(t *testing.T) {
	d, onda, err := analyzeOggOpus(oggDeTeste(7))
	if err != nil || d != 7 || len(onda) != 64 {
		t.Fatalf("duração %d, onda %d, erro %v", d, len(onda), err)
	}
}

// Arquivo cortado em qualquer ponto, ou com tabela de segmentos mentindo, não dá panic.
func TestAnalyzeOggOpusTruncado(t *testing.T) {
	inteiro := oggDeTeste(3)
	for n := 0; n <= len(inteiro); n++ {
		func() {
			defer func() {
				if r := recover(); r != nil {
					t.Fatalf("panic com %d de %d bytes: %v", n, len(inteiro), r)
				}
			}()
			analyzeOggOpus(inteiro[:n])
		}()
	}
	// Cabeçalho dizendo 255 segmentos de 255 bytes num arquivo pequeno
	mentira := make([]byte, 27+255+10)
	copy(mentira, "OggS")
	mentira[26] = 255
	for i := 27; i < 27+255; i++ {
		mentira[i] = 255
	}
	copy(mentira[27+255:], "OpusHead")
	func() {
		defer func() {
			if r := recover(); r != nil {
				t.Fatalf("panic com tabela de segmentos falsa: %v", r)
			}
		}()
		analyzeOggOpus(mentira)
	}()
	// OpusHead cortado logo depois da marca
	cortado := paginaOgg(0, 0, []byte("OpusHead\x01"))
	func() {
		defer func() {
			if r := recover(); r != nil {
				t.Fatalf("panic com OpusHead cortado: %v", r)
			}
		}()
		analyzeOggOpus(cortado)
	}()
}

func TestDocumentMimeType(t *testing.T) {
	casos := map[string]string{
		"zip":                     "application/zip",
		"rar":                     "application/vnd.rar",
		"7z":                      "application/x-7z-compressed",
		"pdf":                     "application/pdf",
		"docx":                    "application/vnd.openxmlformats-officedocument.wordprocessingml.document",
		"semextensaoconhecida123": "application/octet-stream",
	}
	for ext, quer := range casos {
		if got := documentMimeType(ext); got != quer {
			t.Fatalf("%s: %q, quer %q", ext, got, quer)
		}
	}
}
