//go:build windows

package desktop

import (
	"bytes"
	_ "embed"
	"encoding/binary"
	"errors"
	"image"
	"image/png"

	"github.com/lxn/walk"
)

//go:embed app.ico
var appIconICO []byte

// loadAppIcon loads the application icon from the linked Windows PE resource
// first (so Windows selects the crispest size per DPI) and falls back to the
// embedded ICO PNG frame when running without a linked .syso resource.
func loadAppIcon() (*walk.Icon, error) {
	if icon, err := walk.NewIconFromResourceId(1); err == nil {
		return icon, nil
	}
	img, err := decodeEmbeddedICOImage(appIconICO, 48)
	if err != nil {
		return nil, err
	}
	return walk.NewIconFromImage(img)
}

func decodeEmbeddedICOImage(raw []byte, preferredSize int) (image.Image, error) {
	if len(raw) < 6 {
		return nil, errors.New("embedded icon is truncated")
	}
	reserved := binary.LittleEndian.Uint16(raw[0:2])
	kind := binary.LittleEndian.Uint16(raw[2:4])
	count := int(binary.LittleEndian.Uint16(raw[4:6]))
	if reserved != 0 || kind != 1 || count == 0 || len(raw) < 6+count*16 {
		return nil, errors.New("embedded icon has an invalid ICO header")
	}

	var best []byte
	bestDiff := int(^uint(0) >> 1)
	for i := 0; i < count; i++ {
		entry := raw[6+i*16 : 6+(i+1)*16]
		size := int(entry[0])
		if size == 0 {
			size = 256
		}
		length := int(binary.LittleEndian.Uint32(entry[8:12]))
		offset := int(binary.LittleEndian.Uint32(entry[12:16]))
		if length <= 0 || offset < 0 || offset+length > len(raw) {
			continue
		}
		payload := raw[offset : offset+length]
		diff := size - preferredSize
		if diff < 0 {
			diff = -diff
		}
		if diff < bestDiff {
			bestDiff = diff
			best = payload
		}
	}
	if len(best) == 0 {
		return nil, errors.New("embedded icon contains no readable image frames")
	}
	return png.Decode(bytes.NewReader(best))
}
