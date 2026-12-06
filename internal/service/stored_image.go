package service

import (
	"image"
	"io"

	"github.com/magicelemental11/gophprofile/internal/domain"
	"github.com/magicelemental11/gophprofile/internal/imaging"
)

func decodeStoredImage(body io.Reader, format domain.Format) (image.Image, error) {
	source := &imageSource{Reader: body}
	img, err := imaging.Decode(source, format)
	if source.err != nil {
		return nil, source.err
	}
	if err != nil {
		return nil, err
	}
	if _, err := io.Copy(io.Discard, body); err != nil {
		return nil, err
	}
	return img, nil
}

type imageSource struct {
	io.Reader
	err error
}

func (r *imageSource) Read(p []byte) (int, error) {
	n, err := r.Reader.Read(p)
	if err != nil && err != io.EOF && r.err == nil {
		r.err = err
	}
	return n, err
}
