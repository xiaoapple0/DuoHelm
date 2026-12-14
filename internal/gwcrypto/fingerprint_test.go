package gwcrypto

import (
	"crypto/sha256"
	"crypto/x509"
	"encoding/hex"
	"errors"
	"strings"
	"testing"
)

func TestCertFingerprintSHA256(t *testing.T) {
	id, _ := newIdentity(t, "fp", 0, newClock(epoch))
	cert, err := ParseCertificatePEM(id.CertPEM)
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(cert.Raw)
	want := hex.EncodeToString(sum[:])
	got := CertFingerprintSHA256(cert)
	if got != want || got != id.Fingerprint {
		t.Fatalf("指纹 = %q，want %q（id.Fingerprint = %q）", got, want, id.Fingerprint)
	}
	if len(got) != FingerprintHexLen || got != strings.ToLower(got) {
		t.Fatalf("指纹应是 64 位小写十六进制: %q", got)
	}
	if CertFingerprintSHA256(nil) != "" || CertFingerprintSHA256(&x509.Certificate{}) != "" {
		t.Fatal("nil 或没有 DER 的证书必须返回空串")
	}
}

func TestParseFingerprint(t *testing.T) {
	canon := strings.Repeat("0123456789abcdef", 4)
	upper := strings.ToUpper(canon)
	var colon []string
	for i := 0; i < len(canon); i += 2 {
		colon = append(colon, canon[i:i+2])
	}
	colonForm := strings.Join(colon, ":")

	ok := map[string]string{
		"规范小写":      canon,
		"大写规范化为小写":  upper,
		"冒号分隔":      colonForm,
		"冒号分隔且大写":   strings.ToUpper(colonForm),
		"混合大小写":     canon[:32] + upper[32:],
		"全零也是合法的指纹": strings.Repeat("0", 64),
	}
	for name, in := range ok {
		got, err := ParseFingerprint(in)
		if err != nil {
			t.Errorf("%s: 不应出错: %v", name, err)
			continue
		}
		if got != strings.ToLower(strings.ReplaceAll(in, ":", "")) {
			t.Errorf("%s: 规范化结果 %q", name, got)
		}
	}

	bad := map[string]string{
		"空串":            "",
		"过短":            canon[:63],
		"过长":            canon + "0",
		"非十六进制字符":       canon[:63] + "g",
		"非 ASCII 数字":    canon[:63] + "٣",
		"前导空白":          " " + canon[:63],
		"尾随换行":          canon[:63] + "\n",
		"尾随换行（64 字节）":   canon[:62] + "\n\n",
		"sha256: 前缀":    "sha256:" + canon,
		"冒号位置错误":        strings.Replace(colonForm, ":", "-", 1),
		"冒号分隔但含非十六进制":   strings.Replace(colonForm, "01", "zz", 1),
		"冒号分隔少一组":       strings.Join(colon[:31], ":"),
		"冒号分隔多一组":       colonForm + ":00",
		"点分隔":           strings.ReplaceAll(colonForm, ":", "."),
		"Base64 形式的配对码": "ABCD-EFGH",
	}
	for name, in := range bad {
		got, err := ParseFingerprint(in)
		if err == nil || got != "" {
			t.Errorf("%s: 应拒绝，得到 %q, %v", name, got, err)
			continue
		}
		if !errors.Is(err, ErrInvalidFingerprint) {
			t.Errorf("%s: 错误应匹配 ErrInvalidFingerprint: %v", name, err)
		}
		if in != "" && strings.Contains(err.Error(), in) {
			t.Errorf("%s: 错误文本不应回显输入: %v", name, err)
		}
	}
}

func TestFingerprintInListIgnoresInvalidEntries(t *testing.T) {
	fp := strings.Repeat("ab", 32)
	if fingerprintInList(fp, nil) || fingerprintInList(fp, []string{}) {
		t.Fatal("空白名单不能命中")
	}
	if fingerprintInList("", []string{""}) || fingerprintInList("", []string{fp}) {
		t.Fatal("空指纹不能命中，即使白名单里也有空串")
	}
	if fingerprintInList(fp, []string{"", "zz", fp[:63], fp + "0"}) {
		t.Fatal("非法条目不能命中")
	}
	if !fingerprintInList(fp, []string{"", strings.ToUpper(fp)}) {
		t.Fatal("大写的合法条目应当命中（先规范化）")
	}
}

// 篡改指纹的任意 1 个十六进制字符都必须不命中。
func TestFingerprintSingleCharTamperNeverMatches(t *testing.T) {
	id, _ := newIdentity(t, "tamper", 0, newClock(epoch))
	for i := 0; i < len(id.Fingerprint); i++ {
		b := []byte(id.Fingerprint)
		if b[i] == '0' {
			b[i] = '1'
		} else {
			b[i] = '0'
		}
		if fingerprintInList(id.Fingerprint, []string{string(b)}) {
			t.Fatalf("改动第 %d 位后不应命中", i)
		}
	}
	if !fingerprintInList(id.Fingerprint, []string{id.Fingerprint}) {
		t.Fatal("对照：未改动应命中")
	}
}

func TestParseCertificatePEM(t *testing.T) {
	id, _ := newIdentity(t, "pem", 0, newClock(epoch))
	if _, err := ParseCertificatePEM(id.CertPEM); err != nil {
		t.Fatalf("合法 PEM: %v", err)
	}
	if _, err := ParseCertificatePEM(append(append([]byte{}, id.CertPEM...), " \r\n\t"...)); err != nil {
		t.Fatalf("尾随空白应允许: %v", err)
	}
	bad := map[string][]byte{
		"空":          nil,
		"私钥块":        id.Key.Bytes(),
		"两个证书":       append(append([]byte{}, id.CertPEM...), id.CACertPEM...),
		"尾随垃圾":       append(append([]byte{}, id.CertPEM...), "junk"...),
		"损坏的 DER":    []byte("-----BEGIN CERTIFICATE-----\nAAAA\n-----END CERTIFICATE-----\n"),
		"带块头":        []byte("-----BEGIN CERTIFICATE-----\nProc-Type: 4,ENCRYPTED\n\nAAAA\n-----END CERTIFICATE-----\n"),
		"前置垃圾后接合法证书": append([]byte("junk\n"), id.CertPEM...),
	}
	for name, in := range bad {
		if c, err := ParseCertificatePEM(in); err == nil {
			t.Errorf("%s: 应拒绝，得到 %v", name, c != nil)
		}
	}
}
