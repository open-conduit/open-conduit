package modelprovider

import (
	"errors"
	"io"
	"os"
	"unicode/utf8"

	"github.com/open-conduit/open-conduit/extension"
)

// Tailed is an output's last tail bytes (all of it when tail is not positive),
// less the end of a character the cut left at their start.
func Tailed(name, media string, content []byte, tail int64) extension.LiveOutput {
	size := int64(len(content))
	if tail > 0 && size > tail {
		content = wholeStart(content[size-tail:])
	}
	return extension.LiveOutput{Name: name, MediaType: media, Size: size, Content: content}
}

// wholeStart drops the end of a character a tail's cut left at b's start.
func wholeStart(b []byte) []byte {
	for i := 0; i < len(b) && i < utf8.UTFMax; i++ {
		if utf8.RuneStart(b[i]) {
			return b[i:]
		}
	}
	return b // not UTF-8 text: nothing to keep whole
}

// TailedFile is Tailed of the file at path, reading no more of it than that. A
// missing file is an empty output.
func TailedFile(name, media, path string, tail int64) (extension.LiveOutput, error) {
	out := extension.LiveOutput{Name: name, MediaType: media}
	f, err := os.Open(path)
	if errors.Is(err, os.ErrNotExist) {
		return out, nil
	} else if err != nil {
		return out, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return out, err
	}
	size, start := info.Size(), int64(0)
	if tail > 0 && size > tail {
		start = size - tail
	}
	if _, err = f.Seek(start, io.SeekStart); err != nil {
		return out, err
	}
	b, err := io.ReadAll(io.LimitReader(f, size-start))
	out.Size = start + int64(len(b))
	if start > 0 {
		b = wholeStart(b)
	}
	out.Content = b
	return out, err
}
