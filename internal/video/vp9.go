package video

import (
	"encoding/binary"
	"errors"
)

// VP9 VA slice data contains complete compressed frames. Slice offsets are
// relative to the data buffer following each set of VA slice parameters.
func vp9Unit(desc [][3]int, blob []byte) ([]byte, bool, error) {
	var params []byte
	var stride int
	var data []byte
	for _, d := range desc {
		size, n := d[1], d[2]
		if size < 1 || n < 1 || n > len(blob)/size {
			return nil, false, errors.New("invalid VP9 buffer length")
		}
		b := blob[:size*n]
		blob = blob[len(b):]
		switch d[0] {
		case 4:
			if size < 12 {
				return nil, false, errors.New("short VP9 slice parameters")
			}
			params = b
			stride = size
		case 5:
			if len(params) == 0 {
				return nil, false, errors.New("missing VP9 slice parameters")
			}
			total := 0
			for len(params) > 0 {
				p := params[:stride]
				params = params[stride:]
				length := int(binary.LittleEndian.Uint32(p))
				offset := int(binary.LittleEndian.Uint32(p[4:]))
				if length < 1 || length > len(b)-offset || length > len(b)-total || binary.LittleEndian.Uint32(p[8:]) != 0 {
					return nil, false, errors.New("incomplete VP9 slice")
				}
				total += length
				data = append(data, b[offset:offset+length]...)
			}
		}
	}
	if len(blob) != 0 || len(data) == 0 || data[0]>>4 != 8 {
		return nil, false, errors.New("expected a VP9 profile 0 frame")
	}
	return data, data[0]&12 == 0, nil
}
