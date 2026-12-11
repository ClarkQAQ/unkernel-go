//go:build !darwin

package video

import (
	"errors"
	hw "github.com/shibukawa/hwmediacodec"
)

func vp9Available() bool                  { return false }
func newVP9(w, h int) (hw.Decoder, error) { return nil, errors.New("VP9 decoder unavailable") }
