package main

import (
	"image"
	"image/color"
	"image/jpeg"
	"os"

	xdraw "golang.org/x/image/draw"
	"golang.org/x/image/font"
	"golang.org/x/image/font/basicfont"
	"golang.org/x/image/math/fixed"
)

const (
	thumbWidth   = 640 // the most a notification thumbnail is scaled to
	thumbMinFrac = 0.2 // the least of the frame's width a thumbnail shows
)

// drawDetection outlines det on img and labels it with its class and
// confidence above the box, or inside it at the top of the frame, as in the
// video window.
func drawDetection(img *image.RGBA, det detection, frameW int) {
	c := kindColors[classKind(det.class)]
	drawBox(img, det, c, max(2, frameW/400))
	drawLabel(img, det.label(), int(det.x0), int(det.y0), c, max(1, frameW/800))
}

// drawLabel writes text in black on a tab of colour c whose bottom left
// corner is at x, y, or whose top left is there if there is no room above.
// The text is 13 pixels high, times scale.
func drawLabel(img *image.RGBA, text string, x, y int, c color.RGBA, scale int) {
	face := basicfont.Face7x13
	small := image.NewRGBA(image.Rect(0, 0, font.MeasureString(face, text).Ceil()+4, face.Height+2))
	xdraw.Draw(small, small.Rect, image.NewUniform(c), image.Point{}, xdraw.Src)
	d := font.Drawer{Dst: small, Src: image.NewUniform(color.Black), Face: face, Dot: fixed.P(2, face.Ascent+1)}
	d.DrawString(text)
	w, h := small.Rect.Dx()*scale, small.Rect.Dy()*scale
	if y -= h; y < img.Rect.Min.Y {
		y += h
	}
	dst := image.Rect(x, y, x+w, y+h).Intersect(img.Rect)
	for py := dst.Min.Y; py < dst.Max.Y; py++ {
		for px := dst.Min.X; px < dst.Max.X; px++ {
			img.SetRGBA(px, py, small.RGBAAt((px-x)/scale, (py-y)/scale))
		}
	}
}

// thumbRect is the part of a frame to show in a notification about objs:
// around them, with as much space again on each side, at the frame's
// aspect ratio and at least thumbMinFrac of its width.
func thumbRect(objs []detection, frame image.Rectangle) image.Rectangle {
	x0, y0, x1, y1 := objs[0].x0, objs[0].y0, objs[0].x1, objs[0].y1
	for _, o := range objs[1:] {
		x0, y0, x1, y1 = min(x0, o.x0), min(y0, o.y0), max(x1, o.x1), max(y1, o.y1)
	}
	fw, fh := float32(frame.Dx()), float32(frame.Dy())
	w := max(2*(x1-x0), 2*(y1-y0)*fw/fh, thumbMinFrac*fw)
	w = min(w, fw)
	h := w * fh / fw
	cx, cy := (x0+x1)/2, (y0+y1)/2
	left := clampF(cx-w/2, 0, fw-w)
	top := clampF(cy-h/2, 0, fh-h)
	return image.Rect(int(left), int(top), int(left+w), int(top+h)).Intersect(frame)
}

// saveThumb writes the thumbRect of img, scaled to at most thumbWidth
// wide, as a JPEG at path.
func saveThumb(path string, img *image.RGBA, objs []detection) error {
	r := thumbRect(objs, img.Rect)
	w := min(r.Dx(), thumbWidth)
	h := r.Dy() * w / r.Dx()
	thumb := image.NewRGBA(image.Rect(0, 0, w, h))
	xdraw.ApproxBiLinear.Scale(thumb, thumb.Rect, img, r, xdraw.Src, nil)
	return writeJPEG(path, thumb)
}

// writeJPEG writes img to path, removing the file if that fails.
func writeJPEG(path string, img image.Image) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	err = jpeg.Encode(f, img, &jpeg.Options{Quality: 85})
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		os.Remove(path)
	}
	return err
}
