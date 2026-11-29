package cache

import (
	"bufio"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
)

// 缓存索引的二进制编码
//
//	文件 = 魔数 "PGCI" + 版本 (1 字节) + 保存时间 (uvarint, unix 秒) + 若干条目 + 结束标记
//	条目 = URL / Accept / UA (各为 uvarint 长度 + 字节) + 内容哈希 (32 字节原始值)
//	       + Content-Type / Content-Encoding (同上) + 大小 / 最后访问 / 创建时间 / 访问次数 (uvarint)
//	结束标记 = 长度为 0 的 URL + 条目总数 (uvarint); 读到文件尾却没有结束标记说明文件被截断
//
// 相比 JSON 行: 哈希存原始 32 字节而不是 64 个十六进制字符, 没有字段名与引号,
// 体积约一半, 解码不走反射。

const (
	indexMagic     = "PGCI"
	indexVersion   = 1
	indexHashBytes = 32      // sha256
	indexMaxString = 1 << 16 // 单个字符串上限, 超过视为文件损坏
)

var errIndexTruncated = errors.New("index file truncated")

// indexEntry 一个缓存 key; 文件路径不落盘, 恢复时按 cacheDir + hash 还原
type indexEntry struct {
	URL             string
	AcceptHeaders   string
	UserAgent       string
	Hash            string // 十六进制
	ContentType     string
	ContentEncoding string
	Size            int64
	LastAccess      int64 // unix 秒
	CreatedAt       int64
	AccessCount     int64
}

type indexWriter struct {
	w     *bufio.Writer
	buf   [binary.MaxVarintLen64]byte
	hash  [indexHashBytes]byte
	count uint64
}

func newIndexWriter(w io.Writer, savedAt int64) (*indexWriter, error) {
	iw := &indexWriter{w: bufio.NewWriterSize(w, 1<<20)}
	if _, err := iw.w.WriteString(indexMagic); err != nil {
		return nil, err
	}
	if err := iw.w.WriteByte(indexVersion); err != nil {
		return nil, err
	}
	return iw, iw.uvarint(uint64(savedAt))
}

func (iw *indexWriter) uvarint(v uint64) error {
	_, err := iw.w.Write(iw.buf[:binary.PutUvarint(iw.buf[:], v)])
	return err
}

func (iw *indexWriter) str(s string) error {
	if err := iw.uvarint(uint64(len(s))); err != nil {
		return err
	}
	_, err := iw.w.WriteString(s)
	return err
}

// write 写一个条目; 写不进这种格式的 (空 URL / 非 sha256 哈希 / 超长字符串) 返回 false 跳过
func (iw *indexWriter) write(e *indexEntry) (bool, error) {
	if e.URL == "" || len(e.Hash) != indexHashBytes*2 {
		return false, nil
	}
	for _, s := range []string{e.URL, e.AcceptHeaders, e.UserAgent, e.ContentType, e.ContentEncoding} {
		if len(s) > indexMaxString {
			return false, nil
		}
	}
	if _, err := hex.Decode(iw.hash[:], []byte(e.Hash)); err != nil {
		return false, nil
	}
	err := errors.Join(
		iw.str(e.URL), iw.str(e.AcceptHeaders), iw.str(e.UserAgent),
		writeAll(iw.w, iw.hash[:]),
		iw.str(e.ContentType), iw.str(e.ContentEncoding),
		iw.uvarint(uint64(max(e.Size, 0))), iw.uvarint(uint64(max(e.LastAccess, 0))),
		iw.uvarint(uint64(max(e.CreatedAt, 0))), iw.uvarint(uint64(max(e.AccessCount, 0))),
	)
	if err == nil {
		iw.count++
	}
	return err == nil, err
}

func writeAll(w *bufio.Writer, b []byte) error {
	_, err := w.Write(b)
	return err
}

// finish 写结束标记并刷盘缓冲
func (iw *indexWriter) finish() error {
	if err := errors.Join(iw.uvarint(0), iw.uvarint(iw.count)); err != nil {
		return err
	}
	return iw.w.Flush()
}

type indexReader struct {
	r       *bufio.Reader
	buf     []byte
	hash    [indexHashBytes]byte
	interns map[string]string // Content-Type 等取值很少, 复用同一份字符串省内存
	read    uint64
}

func newIndexReader(r io.Reader) (*indexReader, error) {
	ir := &indexReader{r: bufio.NewReaderSize(r, 1<<20), interns: make(map[string]string)}
	head := make([]byte, len(indexMagic)+1)
	if _, err := io.ReadFull(ir.r, head); err != nil {
		return nil, truncated(err)
	}
	if string(head[:len(indexMagic)]) != indexMagic {
		return nil, errors.New("not a cache index file")
	}
	if v := head[len(indexMagic)]; v != indexVersion {
		return nil, fmt.Errorf("unsupported index version %d", v)
	}
	if _, err := ir.uvarint(); err != nil { // 保存时间, 目前只作记录
		return nil, err
	}
	return ir, nil
}

func truncated(err error) error {
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		return errIndexTruncated
	}
	return err
}

func (ir *indexReader) uvarint() (uint64, error) {
	v, err := binary.ReadUvarint(ir.r)
	return v, truncated(err)
}

func (ir *indexReader) bytes(n uint64) ([]byte, error) {
	if n > indexMaxString {
		return nil, fmt.Errorf("index corrupted: string length %d", n)
	}
	if uint64(cap(ir.buf)) < n {
		ir.buf = make([]byte, n)
	}
	b := ir.buf[:n]
	_, err := io.ReadFull(ir.r, b)
	return b, truncated(err)
}

func (ir *indexReader) str(intern bool) (string, error) {
	n, err := ir.uvarint()
	if err != nil || n == 0 {
		return "", err
	}
	b, err := ir.bytes(n)
	if err != nil {
		return "", err
	}
	if !intern {
		return string(b), nil
	}
	if s, ok := ir.interns[string(b)]; ok { // 编译器对这种查找不分配
		return s, nil
	}
	s := string(b)
	ir.interns[s] = s
	return s, nil
}

// next 读下一个条目; 读到结束标记返回 io.EOF, 文件提前结束返回 errIndexTruncated
func (ir *indexReader) next(e *indexEntry) error {
	var err error
	if e.URL, err = ir.str(false); err != nil {
		return err
	}
	if e.URL == "" {
		count, err := ir.uvarint()
		if err != nil {
			return err
		}
		if count != ir.read {
			return fmt.Errorf("index corrupted: read %d entries, trailer says %d", ir.read, count)
		}
		return io.EOF
	}
	if e.AcceptHeaders, err = ir.str(true); err != nil {
		return err
	}
	if e.UserAgent, err = ir.str(true); err != nil {
		return err
	}
	if _, err = io.ReadFull(ir.r, ir.hash[:]); err != nil {
		return truncated(err)
	}
	e.Hash = hex.EncodeToString(ir.hash[:])
	if e.ContentType, err = ir.str(true); err != nil {
		return err
	}
	if e.ContentEncoding, err = ir.str(true); err != nil {
		return err
	}
	for _, dst := range []*int64{&e.Size, &e.LastAccess, &e.CreatedAt, &e.AccessCount} {
		v, err := ir.uvarint()
		if err != nil {
			return err
		}
		*dst = int64(v)
	}
	ir.read++
	return nil
}
