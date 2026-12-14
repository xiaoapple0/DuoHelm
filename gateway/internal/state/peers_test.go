package state

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
)

func TestPeersPersistAcrossReopen(t *testing.T) {
	s, dir := newStore(t)
	if got := s.Fingerprints(); len(got) != 0 {
		t.Fatalf("新数据目录白名单应为空: %v", got)
	}
	a := PairedKernel{Fingerprint: fpA, KernelID: "kernel-a", PairedAtNs: 10}
	if err := s.AddPeer(a); err != nil {
		t.Fatal(err)
	}
	if err := s.AddPeer(a); !errors.Is(err, ErrPeerExists) {
		t.Errorf("重复指纹应返回 ErrPeerExists: %v", err)
	}
	if err := s.AddPeer(PairedKernel{Fingerprint: fpB, KernelID: "kernel-b", PairedAtNs: 11}); err != nil {
		t.Fatal(err)
	}
	re, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	if got := re.Fingerprints(); !slices.Equal(got, []string{fpA, fpB}) {
		t.Errorf("重开后的白名单 = %v", got)
	}
	if got := re.Peers()[0]; got != a {
		t.Errorf("条目应原样持久化: %+v", got)
	}
}

func TestPeersReturnCopies(t *testing.T) {
	s, _ := newStore(t)
	if err := s.AddPeer(PairedKernel{Fingerprint: fpA, KernelID: "k", PairedAtNs: 1}); err != nil {
		t.Fatal(err)
	}
	s.Fingerprints()[0] = "x"
	s.Peers()[0].KernelID = "evil"
	if s.Fingerprints()[0] != fpA || s.Peers()[0].KernelID != "k" {
		t.Error("返回值必须是副本，修改不得影响内部快照")
	}
}

func TestAddPeerRejectsInvalidEntries(t *testing.T) {
	s, _ := newStore(t)
	bad := map[string]PairedKernel{
		"空指纹":       {Fingerprint: "", KernelID: "k", PairedAtNs: 1},
		"大写指纹":      {Fingerprint: strings.ToUpper(fpA), KernelID: "k", PairedAtNs: 1},
		"冒号写法指纹":    {Fingerprint: "aa:" + fpA[3:], KernelID: "k", PairedAtNs: 1},
		"短指纹":       {Fingerprint: fpA[:62], KernelID: "k", PairedAtNs: 1},
		"空内核标识":     {Fingerprint: fpA, KernelID: "", PairedAtNs: 1},
		"超长内核标识":    {Fingerprint: fpA, KernelID: strings.Repeat("k", MaxKernelIDLen+1), PairedAtNs: 1},
		"内核标识含换行":   {Fingerprint: fpA, KernelID: "k\n", PairedAtNs: 1},
		"内核标识非UTF8": {Fingerprint: fpA, KernelID: "k\xff", PairedAtNs: 1},
		"零时间":       {Fingerprint: fpA, KernelID: "k", PairedAtNs: 0},
	}
	for name, p := range bad {
		if err := s.AddPeer(p); err == nil {
			t.Errorf("%s 应被拒绝", name)
		}
	}
	if len(s.Peers()) != 0 {
		t.Errorf("非法条目不得进入白名单: %v", s.Peers())
	}
}

func TestAddPeerPersistFailureLeavesWhitelistUnchanged(t *testing.T) {
	s, dir := newStore(t)
	blockWrites(t, dir, peersFile)
	if err := s.AddPeer(PairedKernel{Fingerprint: fpA, KernelID: "k", PairedAtNs: 1}); err == nil {
		t.Fatal("落盘失败必须返回错误")
	}
	if got := s.Fingerprints(); len(got) != 0 {
		t.Errorf("落盘失败时内存白名单不得变化（否则重启后丢失授权却仍在放行）: %v", got)
	}
	noTempFiles(t, dir)
}

func TestRemoveAndClearPeers(t *testing.T) {
	s, dir := newStore(t)
	for i, fp := range []string{fpA, fpB} {
		if err := s.AddPeer(PairedKernel{Fingerprint: fp, KernelID: "k", PairedAtNs: int64(i + 1)}); err != nil {
			t.Fatal(err)
		}
	}
	if ok, err := s.RemovePeer(strings.Repeat("c", 64)); ok || err != nil {
		t.Errorf("移除不存在的指纹应返回 false,nil: %v %v", ok, err)
	}
	if ok, err := s.RemovePeer(fpA); !ok || err != nil {
		t.Fatalf("RemovePeer: %v %v", ok, err)
	}
	re, _ := Open(dir)
	if got := re.Fingerprints(); !slices.Equal(got, []string{fpB}) {
		t.Errorf("移除后重开 = %v", got)
	}
	if n, err := s.ClearPeers(); n != 1 || err != nil {
		t.Fatalf("ClearPeers: %d %v", n, err)
	}
	if n, err := s.ClearPeers(); n != 0 || err != nil {
		t.Errorf("空白名单 ClearPeers 应为 0,nil: %d %v", n, err)
	}
	re, _ = Open(dir)
	if len(re.Fingerprints()) != 0 {
		t.Error("清空后重开应为空")
	}
}

func TestUnpairPersistFailureKeepsWhitelist(t *testing.T) {
	s, dir := newStore(t)
	if err := s.AddPeer(PairedKernel{Fingerprint: fpA, KernelID: "k", PairedAtNs: 1}); err != nil {
		t.Fatal(err)
	}
	// 把 peers.json 换成目录会让 Open 判为损坏，所以先让写入失败：直接占住重命名目标需要先删掉原文件。
	removePeersFile(t, dir)
	blockWrites(t, dir, peersFile)
	if _, err := s.ClearPeers(); err == nil {
		t.Error("落盘失败 ClearPeers 必须报错")
	}
	if got := s.Fingerprints(); !slices.Equal(got, []string{fpA}) {
		t.Errorf("unpair 落盘失败时白名单必须保持（调用方据此报告失败）: %v", got)
	}
	if _, err := s.RemovePeer(fpA); err == nil {
		t.Error("落盘失败 RemovePeer 必须报错")
	}
	if got := s.Fingerprints(); !slices.Equal(got, []string{fpA}) {
		t.Errorf("白名单应保持: %v", got)
	}
}

func TestOpenFailsClosedOnCorruptPeers(t *testing.T) {
	good := `{"version":1,"peers":[{"fingerprint":"` + fpA + `","kernel_id":"k","paired_at_ns":1}]}`
	cases := map[string]string{
		"乱码":        "not json",
		"空文件":       "",
		"版本不认识":     `{"version":2,"peers":[]}`,
		"缺peers":    `{"version":1}`,
		"peers为空值":  `{"version":1,"peers":null}`,
		"未知字段":      `{"version":1,"peers":[],"x":1}`,
		"重复顶层键":     `{"version":1,"peers":[],"peers":[]}`,
		"大小写变体":     `{"Version":1,"peers":[]}`,
		"条目未知字段":    `{"version":1,"peers":[{"fingerprint":"` + fpA + `","kernel_id":"k","paired_at_ns":1,"x":1}]}`,
		"条目缺字段":     `{"version":1,"peers":[{"fingerprint":"` + fpA + `"}]}`,
		"大写指纹":      strings.Replace(good, fpA, strings.ToUpper(fpA), 1),
		"重复指纹":      `{"version":1,"peers":[{"fingerprint":"` + fpA + `","kernel_id":"k","paired_at_ns":1},{"fingerprint":"` + fpA + `","kernel_id":"k","paired_at_ns":2}]}`,
		"尾随内容":      good + "{}",
		"条目重复键":     `{"version":1,"peers":[{"fingerprint":"evil","fingerprint":"` + fpA + `","kernel_id":"k","paired_at_ns":1}]}`,
		"条目大小写变体":   `{"version":1,"peers":[{"Fingerprint":"` + fpA + `","kernel_id":"k","paired_at_ns":1}]}`,
		"条目字段为null": `{"version":1,"peers":[{"fingerprint":"` + fpA + `","kernel_id":null,"paired_at_ns":1}]}`,
		"条目为null":   `{"version":1,"peers":[null]}`,
		"条目非对象":     `{"version":1,"peers":[1]}`,
	}
	for name, content := range cases {
		s, dir := newStore(t)
		_ = s
		writeRaw(t, dir, peersFile, content)
		if _, err := Open(dir); !errors.Is(err, ErrCorrupt) {
			t.Errorf("%s: 损坏的白名单必须让 Open 失败（不得当作空白名单），得到 %v", name, err)
		}
		if got := readRaw(t, dir, peersFile); got != content {
			t.Errorf("%s: 损坏的文件不得被覆盖", name)
		}
	}
	_, dir := newStore(t)
	writeRaw(t, dir, peersFile, good)
	if _, err := Open(dir); err != nil {
		t.Errorf("合法内容应通过: %v", err)
	}
}

func TestConcurrentReadersDuringWrites(t *testing.T) {
	s, _ := newStore(t)
	var wg sync.WaitGroup
	stop := make(chan struct{})
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-stop:
					return
				default:
					_ = s.Fingerprints()
					_ = s.Config()
				}
			}
		}()
	}
	for i := range 10 {
		fp := fmt.Sprintf("%064x", i+1)
		if err := s.AddPeer(PairedKernel{Fingerprint: fp, KernelID: "k", PairedAtNs: int64(i + 1)}); err != nil {
			t.Error(err)
		}
		cfg := DefaultConfig()
		cfg.MaxCallsPerMinute = uint32(10 + i)
		if err := s.SaveConfig(cfg); err != nil {
			t.Error(err)
		}
	}
	close(stop)
	wg.Wait()
	if len(s.Fingerprints()) != 10 {
		t.Errorf("白名单应有 10 项: %d", len(s.Fingerprints()))
	}
}
