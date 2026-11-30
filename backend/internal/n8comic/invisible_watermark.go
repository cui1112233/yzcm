package n8comic

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"hash/crc32"
	"image"
	"image/jpeg"
	"image/png"
)

const invisibleWatermarkBits = 128

// compressImageForUploadWithWatermark runs the normal N8 size/format path
// first, then stamps the exact bytes that will be hashed and uploaded. The
// watermark value is already an irreversible per-page digest; only a second
// digest of it is stored in file metadata.
func compressImageForUploadWithWatermark(content []byte, mediaType, watermark string) ([]byte, string, error) {
	compressed, uploadType, err := compressImageForUpload(content, mediaType)
	if err != nil || watermark == "" {
		return compressed, uploadType, err
	}
	marked, err := applyInvisibleWatermark(compressed, uploadType, watermark)
	if err != nil {
		return nil, uploadType, err
	}
	return marked, uploadType, nil
}

func applyInvisibleWatermark(content []byte, mediaType, watermark string) ([]byte, error) {
	source, _, err := image.Decode(bytes.NewReader(content))
	if err != nil {
		return nil, fmt.Errorf("隐形图片标识无法读取最终图片：%w", err)
	}
	frame := image.NewRGBA(source.Bounds())
	for y := source.Bounds().Min.Y; y < source.Bounds().Max.Y; y++ {
		for x := source.Bounds().Min.X; x < source.Bounds().Max.X; x++ {
			frame.Set(x, y, source.At(x, y))
		}
	}
	digest := sha256.Sum256([]byte(watermark))
	applyPixelDigest(frame, digest)
	privateValue := hex.EncodeToString(digest[:16])

	switch mediaType {
	case "image/png":
		var encoded bytes.Buffer
		if err := png.Encode(&encoded, frame); err != nil {
			return nil, fmt.Errorf("隐形图片标识写入 PNG 失败：%w", err)
		}
		return insertPNGTextChunk(encoded.Bytes(), "yzcm.render", privateValue)
	case "image/jpeg":
		var last []byte
		for _, quality := range []int{95, 90, 85, 80, 72} {
			var encoded bytes.Buffer
			if err := jpeg.Encode(&encoded, frame, &jpeg.Options{Quality: quality}); err != nil {
				return nil, fmt.Errorf("隐形图片标识写入 JPEG 失败：%w", err)
			}
			last = encoded.Bytes()
			if len(last)+64 <= n8ImageMaxBytes() {
				break
			}
		}
		return insertJPEGComment(last, "yzcm.render="+privateValue), nil
	default:
		return nil, fmt.Errorf("隐形图片标识暂不支持最终格式 %s", fallbackMediaType(mediaType))
	}
}

func applyPixelDigest(dst *image.RGBA, digest [sha256.Size]byte) {
	if dst == nil || dst.Rect.Empty() {
		return
	}
	width := dst.Rect.Dx()
	bits := min(invisibleWatermarkBits, dst.Rect.Dx()*dst.Rect.Dy())
	for index := 0; index < bits; index++ {
		x := dst.Rect.Max.X - 1 - index%width
		y := dst.Rect.Max.Y - 1 - index/width
		pixel := dst.RGBAAt(x, y)
		bit := (digest[index/8] >> uint(7-index%8)) & 1
		channel := (int(digest[(index+16)%len(digest)]) + index) % 3
		switch channel {
		case 0:
			pixel.R = (pixel.R &^ 1) | bit
		case 1:
			pixel.G = (pixel.G &^ 1) | bit
		default:
			pixel.B = (pixel.B &^ 1) | bit
		}
		dst.SetRGBA(x, y, pixel)
	}
}

func insertPNGTextChunk(content []byte, key, value string) ([]byte, error) {
	const signatureSize = 8
	if len(content) < signatureSize || !bytes.Equal(content[:signatureSize], []byte("\x89PNG\r\n\x1a\n")) {
		return nil, fmt.Errorf("隐形图片标识遇到无效 PNG")
	}
	data := append(append([]byte(key), 0), []byte(value)...)
	chunk := make([]byte, 12+len(data))
	binary.BigEndian.PutUint32(chunk[:4], uint32(len(data)))
	copy(chunk[4:8], "tEXt")
	copy(chunk[8:8+len(data)], data)
	checksum := crc32.NewIEEE()
	_, _ = checksum.Write(chunk[4 : 8+len(data)])
	binary.BigEndian.PutUint32(chunk[8+len(data):], checksum.Sum32())

	for offset := signatureSize; offset+12 <= len(content); {
		length := int(binary.BigEndian.Uint32(content[offset : offset+4]))
		end := offset + 12 + length
		if length < 0 || end > len(content) {
			return nil, fmt.Errorf("隐形图片标识遇到损坏的 PNG 数据")
		}
		if string(content[offset+4:offset+8]) == "IEND" {
			out := make([]byte, 0, len(content)+len(chunk))
			out = append(out, content[:offset]...)
			out = append(out, chunk...)
			out = append(out, content[offset:]...)
			return out, nil
		}
		offset = end
	}
	return nil, fmt.Errorf("隐形图片标识找不到 PNG 结束标记")
}

func insertJPEGComment(content []byte, comment string) []byte {
	if len(content) < 2 || content[0] != 0xff || content[1] != 0xd8 {
		return content
	}
	payload := []byte(comment)
	segment := make([]byte, 4+len(payload))
	segment[0], segment[1] = 0xff, 0xfe
	binary.BigEndian.PutUint16(segment[2:4], uint16(len(payload)+2))
	copy(segment[4:], payload)
	out := make([]byte, 0, len(content)+len(segment))
	out = append(out, content[:2]...)
	out = append(out, segment...)
	out = append(out, content[2:]...)
	return out
}
