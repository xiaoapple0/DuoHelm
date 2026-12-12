package connectwire

import (
	"bytes"
	"errors"
	"io"
	"testing"
)

func TestRoundTripAndEnd(t *testing.T) {
	var buf bytes.Buffer
	buf.Write(Encode(FlagData, []byte(`{"seq":1}`)))
	buf.Write(Encode(FlagData, []byte(`{"seq":2}`)))
	buf.Write(Encode(FlagEndStream, EndPayload("", "")))
	for i, want := range []string{`{"seq":1}`, `{"seq":2}`, `{}`} {
		flag, p, err := Read(&buf)
		if err != nil || string(p) != want {
			t.Fatalf("第 %d 帧: flag=%d payload=%q err=%v", i, flag, p, err)
		}
	}
	if _, _, err := Read(&buf); !errors.Is(err, io.EOF) {
		t.Fatalf("帧边界上的结束应是 io.EOF，得到 %v", err)
	}
}

func TestReadRejectsBadFrames(t *testing.T) {
	cases := map[string][]byte{
		"压缩帧":   Encode(0x01, []byte(`{}`)),
		"未知标志":  Encode(0x80, []byte(`{}`)),
		"超长":    {0x00, 0xff, 0xff, 0xff, 0xff},
		"头部被截断": {0x00, 0x00, 0x00},
		"负载被截断": Encode(FlagData, []byte(`{"a":1}`))[:7],
	}
	for name, raw := range cases {
		if _, _, err := Read(bytes.NewReader(raw)); err == nil {
			t.Errorf("%s: 应报错", name)
		}
	}
	if _, _, err := Read(bytes.NewReader(Encode(FlagData, []byte(`{"a":1}`))[:7])); !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Errorf("负载被截断应是 ErrUnexpectedEOF，得到 %v", err)
	}
}

func TestReadSingleMessage(t *testing.T) {
	if p, err := ReadSingleMessage(bytes.NewReader(Encode(FlagData, []byte(`{"afterSeq":3}`)))); err != nil || string(p) != `{"afterSeq":3}` {
		t.Fatalf("合法请求: %q %v", p, err)
	}
	bad := map[string][]byte{
		"空":      nil,
		"裸 JSON": []byte(`{"afterSeq":3}`),
		"结束帧":    Encode(FlagEndStream, []byte(`{}`)),
		"多余内容":   append(Encode(FlagData, []byte(`{}`)), 0x00),
		"两帧":     append(Encode(FlagData, []byte(`{}`)), Encode(FlagData, []byte(`{}`))...),
	}
	for name, raw := range bad {
		if _, err := ReadSingleMessage(bytes.NewReader(raw)); err == nil {
			t.Errorf("%s: 应报错", name)
		}
	}
}

func TestParseEnd(t *testing.T) {
	if e, err := ParseEnd([]byte(`{}`)); err != nil || e != nil {
		t.Fatalf("正常结束: %v %v", e, err)
	}
	e, err := ParseEnd(EndPayload("out_of_range", "太旧"))
	if err != nil || e == nil || e.Code != "out_of_range" || e.Message != "太旧" {
		t.Fatalf("带错误: %v %v", e, err)
	}
	for _, bad := range []string{``, `[]`, `{"error":{}}`, `{"error":{"code":""}}`, `{"bogus":1}`, `{}}`, `{} {}`} {
		if _, err := ParseEnd([]byte(bad)); err == nil {
			t.Errorf("%q 应报错", bad)
		}
	}
}
