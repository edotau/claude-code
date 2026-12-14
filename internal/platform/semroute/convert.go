package semroute

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"sort"
)

type tensorInfo struct {
	DType   string `json:"dtype"`
	Shape   []int  `json:"shape"`
	Offsets [2]int `json:"data_offsets"`
}

// Convert builds a SEMT1 table from a model2vec safetensors file (one F32 "embeddings" tensor) and its vocab, where
// vocab[i] names row i; rows are quantized to int8 with one scale each.
func Convert(safetensors []byte, vocab []string) ([]byte, error) {
	rows, dim, data, err := embeddingsTensor(safetensors)
	if err != nil {
		return nil, err
	}
	if len(vocab) != rows {
		return nil, fmt.Errorf("semroute: vocab has %d tokens, tensor has %d rows", len(vocab), rows)
	}
	order := make([]int, rows)
	for i := range order {
		order[i] = i
	}
	sort.Slice(order, func(a, b int) bool { return vocab[order[a]] < vocab[order[b]] })
	var blob bytes.Buffer
	offsets := make([]byte, 4*(rows+1))
	scales := make([]byte, 4*rows)
	quant := make([]byte, rows*dim)
	for i, src := range order {
		binary.LittleEndian.PutUint32(offsets[4*i:], uint32(blob.Len()))
		blob.WriteString(vocab[src])
		scale := quantizeRow(data[src*dim*4:(src+1)*dim*4], quant[i*dim:(i+1)*dim])
		binary.LittleEndian.PutUint32(scales[4*i:], math.Float32bits(scale))
	}
	binary.LittleEndian.PutUint32(offsets[4*rows:], uint32(blob.Len()))
	out := make([]byte, headerSize, headerSize+len(offsets)+blob.Len()+len(scales)+len(quant))
	copy(out, magic)
	binary.LittleEndian.PutUint32(out[8:], uint32(dim))
	binary.LittleEndian.PutUint32(out[12:], uint32(rows))
	binary.LittleEndian.PutUint32(out[16:], uint32(blob.Len()))
	out = append(append(append(append(out, offsets...), blob.Bytes()...), scales...), quant...)
	return out, nil
}

func embeddingsTensor(raw []byte) (rows, dim int, data []byte, err error) {
	if len(raw) < 8 {
		return 0, 0, nil, errors.New("semroute: safetensors file is too short")
	}
	n := binary.LittleEndian.Uint64(raw[:8])
	if n > uint64(len(raw)-8) {
		return 0, 0, nil, errors.New("semroute: safetensors header runs past the file")
	}
	var hdr map[string]json.RawMessage
	if err := json.Unmarshal(raw[8:8+n], &hdr); err != nil {
		return 0, 0, nil, fmt.Errorf("semroute: safetensors header: %w", err)
	}
	var info tensorInfo
	if err := json.Unmarshal(hdr["embeddings"], &info); err != nil || info.DType != "F32" || len(info.Shape) != 2 {
		return 0, 0, nil, errors.New("semroute: want one F32 [rows, dim] tensor named embeddings")
	}
	rows, dim = info.Shape[0], info.Shape[1]
	body := raw[8+n:]
	if info.Offsets[1]-info.Offsets[0] != rows*dim*4 || info.Offsets[1] > len(body) {
		return 0, 0, nil, errors.New("semroute: embeddings offsets do not match its shape")
	}
	return rows, dim, body[info.Offsets[0]:info.Offsets[1]], nil
}

// quantizeRow writes round(v/scale) per float into dst and returns scale = max|v|/127.
func quantizeRow(src, dst []byte) float32 {
	var peak float32
	for j := range dst {
		peak = max(peak, float32(math.Abs(float64(math.Float32frombits(binary.LittleEndian.Uint32(src[4*j:]))))))
	}
	if peak == 0 {
		return 0
	}
	scale := peak / 127
	for j := range dst {
		v := math.Float32frombits(binary.LittleEndian.Uint32(src[4*j:]))
		dst[j] = byte(int8(math.Round(float64(v / scale))))
	}
	return scale
}
