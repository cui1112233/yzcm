package n8comic

import (
	"bytes"
	"crypto/md5"
	"image"
	"image/color"
	"image/png"
	"math/rand"
	"testing"
)

func solidPNG(t *testing.T, width, height int, fill color.RGBA) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, width, height))
	for y := 0; y < height; y++ {
		for x := 0; x < width; x++ {
			img.SetRGBA(x, y, fill)
		}
	}
	var out bytes.Buffer
	if err := png.Encode(&out, img); err != nil {
		t.Fatal(err)
	}
	return out.Bytes()
}

func TestCompressImageForUploadWithInvisibleWatermarkIsStableAndDistinct(t *testing.T) {
	original := solidPNG(t, 64, 64, color.RGBA{R: 120, G: 121, B: 122, A: 255})
	first, firstType, err := compressImageForUploadWithWatermark(original, "image/png", "page-digest-a")
	if err != nil {
		t.Fatal(err)
	}
	again, againType, err := compressImageForUploadWithWatermark(original, "image/png", "page-digest-a")
	if err != nil {
		t.Fatal(err)
	}
	other, otherType, err := compressImageForUploadWithWatermark(original, "image/png", "page-digest-b")
	if err != nil {
		t.Fatal(err)
	}
	if firstType != "image/png" || againType != firstType || otherType != firstType {
		t.Fatalf("unexpected upload types: %q %q %q", firstType, againType, otherType)
	}
	if !bytes.Equal(first, again) {
		t.Fatal("the same page digest must produce byte-identical upload content")
	}
	if md5.Sum(first) == md5.Sum(other) {
		t.Fatal("different page digests must produce different final upload signatures")
	}
	if !bytes.Contains(first, []byte("yzcm.render")) {
		t.Fatal("PNG upload is missing the private render digest")
	}
	for _, forbidden := range [][]byte{[]byte("page-digest-a"), []byte("alice"), []byte("secret book title")} {
		if bytes.Contains(first, forbidden) {
			t.Fatalf("PNG private metadata leaked raw input %q", forbidden)
		}
	}
}

func TestCompressImageForUploadWithInvisibleWatermarkChangesRGBByAtMostOne(t *testing.T) {
	original := solidPNG(t, 64, 64, color.RGBA{R: 120, G: 121, B: 122, A: 173})
	marked, mediaType, err := compressImageForUploadWithWatermark(original, "image/png", "page-digest")
	if err != nil || mediaType != "image/png" {
		t.Fatalf("watermark PNG: type=%q err=%v", mediaType, err)
	}
	before, err := png.Decode(bytes.NewReader(original))
	if err != nil {
		t.Fatal(err)
	}
	after, err := png.Decode(bytes.NewReader(marked))
	if err != nil {
		t.Fatal(err)
	}
	changed := 0
	for y := 0; y < before.Bounds().Dy(); y++ {
		for x := 0; x < before.Bounds().Dx(); x++ {
			br, bg, bb, ba := before.At(x, y).RGBA()
			ar, ag, ab, aa := after.At(x, y).RGBA()
			for _, delta := range []int{int(ar>>8) - int(br>>8), int(ag>>8) - int(bg>>8), int(ab>>8) - int(bb>>8)} {
				if delta < -1 || delta > 1 {
					t.Fatalf("visible RGB delta %d at %d,%d", delta, x, y)
				}
				if delta != 0 {
					changed++
				}
			}
			if aa != ba {
				t.Fatalf("alpha changed at %d,%d", x, y)
			}
		}
	}
	if changed < 32 {
		t.Fatalf("expected a multi-pixel mark, only %d channels changed", changed)
	}
}

func TestCompressImageForUploadWithInvisibleWatermarkSurvivesCompressionPath(t *testing.T) {
	t.Setenv("QIANTIE_N8_IMAGE_MAX_BYTES", "524288")
	img := image.NewRGBA(image.Rect(0, 0, 1024, 1024))
	random := rand.New(rand.NewSource(88))
	if _, err := random.Read(img.Pix); err != nil {
		t.Fatal(err)
	}
	for offset := 3; offset < len(img.Pix); offset += 4 {
		img.Pix[offset] = 255
	}
	var source bytes.Buffer
	if err := png.Encode(&source, img); err != nil {
		t.Fatal(err)
	}
	first, firstType, err := compressImageForUploadWithWatermark(source.Bytes(), "image/png", "compressed-a")
	if err != nil {
		t.Fatal(err)
	}
	other, otherType, err := compressImageForUploadWithWatermark(source.Bytes(), "image/png", "compressed-b")
	if err != nil {
		t.Fatal(err)
	}
	if firstType != "image/jpeg" || otherType != firstType {
		t.Fatalf("expected real compression to JPEG, got %q and %q", firstType, otherType)
	}
	if len(first) > n8ImageMaxBytes() || len(other) > n8ImageMaxBytes() {
		t.Fatalf("watermarked compressed image exceeds limit: %d, %d", len(first), len(other))
	}
	if md5.Sum(first) == md5.Sum(other) {
		t.Fatal("compression erased the per-page watermark distinction")
	}
}
