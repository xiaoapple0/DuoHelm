package main

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"time"
)

// passfileID 是口令文件候选在报告里的短名；它不是系统密钥库候选，不在 candidates() 里，只经 -mode passfile 运行。
const passfileID = "passfile"

// funcParams 是功能检查（读写 / 错误口令 / 篡改）使用的 kdf 参数：取规格允许的最小值，让这些检查在慢 runner 上也很快。
// 参数建议与耗时实测见 timingGrid 与 recommendedKDF。
var funcParams = kdfParams{Time: 1, MemoryKiB: 64 * 1024, Threads: 1}

// recommendedKDF 是本探针给出的 Argon2id 参数建议（128 MiB、time 3、threads 4；依据见 README 的实测结论）；kdf-target 检查在每个平台上验证它满足“解锁 ≤ 1 秒”。
var recommendedKDF = kdfParams{Time: 3, MemoryKiB: 128 * 1024, Threads: 4}

// unlockBudget 是 Issue 要求的单次解锁耗时目标。
const unlockBudget = time.Second

// timingRuns 是每个参数组合在预热之后的计时次数。
const timingRuns = 5

// runPassfile 运行候选 4 的全部检查项，返回结果。口令由本进程随机生成，不经命令行 / 环境变量 / 文件；条目值以 marker 开头。
func runPassfile(marker string, runs int) []Result {
	var results []Result
	emit := func(r Result) { results = append(results, r) }
	s := &suite{cand: Candidate{ID: passfileID, Title: "口令加密文件"}, mode: "passfile", marker: marker, opTimeout: defaultOpTimeout, emit: emit}

	pb := make([]byte, 24)
	if _, err := rand.Read(pb); err != nil {
		s.harness("setup", "生成随机口令失败：%v", err)
		return results
	}
	c := &pfChecks{s: s, pass: []byte("pw-" + hex.EncodeToString(pb)), marker: marker}
	dir, err := os.MkdirTemp("", "p3-passfile-")
	if err != nil {
		s.harness("setup", "创建临时目录失败：%v", err)
		return results
	}
	c.dir = dir
	defer func() {
		if err := os.RemoveAll(dir); err != nil {
			s.harness("cleanup", "删除临时目录 %s 失败：%v", dir, err)
		} else {
			s.res("cleanup", StatusPass, "临时目录已删除（探针只在该目录里读写）")
		}
	}()

	s.checkCGO()
	s.res("env", StatusInfo, "%s/%s，%s，NumCPU=%d，GOMAXPROCS=%d", runtime.GOOS, runtime.GOARCH, runtime.Version(), runtime.NumCPU(), runtime.GOMAXPROCS(0))

	c.checkStore()
	c.checkRoundTrip()
	c.checkWrongPassphrase()
	c.checkTamper()
	c.checkBounds()
	c.checkMalformed()
	c.checkPerm()
	c.checkLeaks()
	s.res("known-limits", StatusInfo, "已知且不防护：删除条目 / 回滚到旧版本文件（整文件重放）不会被发现；口令错误与 kdf 在合法范围内被篡改无法区分；探针未做目录 fsync 与多进程并发写")
	if runs > 0 { // runs<=0 跳过耗时网格（单元测试用：网格要跑几十次真实 Argon2）
		c.timingGrid(runs)
	}
	return results
}

type pfChecks struct {
	s      *suite
	dir    string
	pass   []byte
	marker string
	n      int
	errs   []string // 全部检查中收集到的错误文本，供泄漏检查扫描
}

func (c *pfChecks) note(err error) {
	if err != nil {
		c.errs = append(c.errs, err.Error())
	}
}

func (c *pfChecks) newPath() string {
	c.n++
	return filepath.Join(c.dir, fmt.Sprintf("secrets-%d.enc", c.n))
}

// build 在新路径上创建口令文件并写入 entries（id → 值），关闭后返回路径。
func (c *pfChecks) build(entries map[string][]byte) (string, error) {
	path := c.newPath()
	pf, err := createPassFile(path, c.pass, funcParams)
	if err != nil {
		return "", err
	}
	defer func() { _ = pf.Close() }()
	ids := make([]string, 0, len(entries))
	for id := range entries {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	for _, id := range ids {
		if err := pf.Set(id, entries[id]); err != nil {
			return "", err
		}
	}
	return path, nil
}

// mutate 读出文件、解码成结构、交给 fn 修改后原样写回（保留 0600）。
func mutate(path string, fn func(*pfFile)) error {
	raw, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	var f pfFile
	if err := json.Unmarshal(raw, &f); err != nil {
		return err
	}
	fn(&f)
	out, err := json.MarshalIndent(f, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(path, out, 0o600)
}

// expect 把 err 与期望的错误比对并输出结果；want==nil 表示期望成功。
func (c *pfChecks) expect(check, what string, err, want error) {
	c.note(err)
	switch {
	case want == nil && err == nil:
		c.s.res(check, StatusPass, "%s：成功", what)
	case want == nil:
		c.s.res(check, StatusFail, "%s：期望成功，得到错误：%s", what, shorten(err.Error(), 200))
	case err == nil:
		c.s.res(check, StatusFail, "%s：期望被拒绝（%v），却成功了", what, want)
	case errors.Is(err, want):
		c.s.res(check, StatusPass, "%s：被拒绝（%s）", what, shorten(err.Error(), 120))
	default:
		c.s.res(check, StatusFail, "%s：被拒绝但错误类型不对，期望 %v，得到 %s", what, want, shorten(err.Error(), 200))
	}
}

// ---- 与系统密钥库候选共用的检查项：写 / 读 / 覆盖 / 删 / 不存在 / 大小 / 条目名 / 值 ----

func (c *pfChecks) checkStore() {
	path := c.newPath()
	pf, err := createPassFile(path, c.pass, funcParams)
	if err != nil {
		c.s.res("avail", StatusFail, "创建口令文件失败：%s", shorten(err.Error(), 200))
		return
	}
	c.s.res("avail", StatusPass, "已创建并解锁（%s）", funcParams)
	ts := newTrackedStore(passFileStore{pf}, c.s.opTimeout)
	c.s.checkMissing(ts)
	c.s.checkCRUD(ts)
	c.s.checkSizes(ts)
	c.s.checkNames(ts)
	c.s.checkValues(ts)
	c.s.cleanup(ts)
	c.s.checkErrorLeak(ts)
	_ = pf.Close()
}

// checkRoundTrip：写入后关闭、重新用同一口令打开，读回一致（持久化与重新派生密钥都经过）。
func (c *pfChecks) checkRoundTrip() {
	want := makeValue(c.marker, 100)
	path, err := c.build(map[string][]byte{"openai": want})
	if err != nil {
		c.s.res("roundtrip", StatusFail, "建库失败：%s", shorten(err.Error(), 200))
		return
	}
	pf, err := openPassFile(path, c.pass)
	if err != nil {
		c.s.res("roundtrip", StatusFail, "用正确口令重新打开失败：%s", shorten(err.Error(), 200))
		return
	}
	defer func() { _ = pf.Close() }()
	got, err := pf.Get("openai")
	switch {
	case err != nil:
		c.s.res("roundtrip", StatusFail, "重新打开后读取失败：%s", shorten(err.Error(), 200))
	case !bytes.Equal(got, want):
		c.s.res("roundtrip", StatusFail, "重新打开后读到的值与写入不一致")
	default:
		c.s.res("roundtrip", StatusPass, "写入、关闭、用同一口令重新打开、读回一致")
	}
}

// checkWrongPassphrase：错误口令被拒；空库（只有校验块）同样被拒。
func (c *pfChecks) checkWrongPassphrase() {
	wrong := append(append([]byte(nil), c.pass...), 'x')

	path, err := c.build(map[string][]byte{"a": makeValue(c.marker, 40)})
	if err != nil {
		c.s.res("wrong-passphrase", StatusFail, "建库失败：%s", shorten(err.Error(), 200))
		return
	}
	pf, err := openPassFile(path, wrong)
	if pf != nil {
		_ = pf.Close()
	}
	c.expect("wrong-passphrase", "含条目的文件用错误口令（多一个字符）打开", err, errPFBadPassphrase)

	empty, err := c.build(nil)
	if err != nil {
		c.s.res("wrong-passphrase-empty", StatusFail, "建库失败：%s", shorten(err.Error(), 200))
		return
	}
	pf, err = openPassFile(empty, wrong)
	if pf != nil {
		_ = pf.Close()
	}
	c.expect("wrong-passphrase-empty", "空库（只有校验块）用错误口令打开", err, errPFBadPassphrase)

	pf, err = openPassFile(path, nil)
	if pf != nil {
		_ = pf.Close()
	}
	c.expect("wrong-passphrase-empty-pass", "含条目的文件用空口令打开", err, errPFBadPassphrase)
}

// checkTamper：密文 / nonce / 移花接木 / 校验块 / kdf 参数 / 盐被篡改都必须被拒绝，且被拒时不返回任何明文。
func (c *pfChecks) checkTamper() {
	val := makeValue(c.marker, 64)
	entries := map[string][]byte{"a": val, "b": makeValue(c.marker, 50)}

	// 条目级：打开成功（校验块没动），读取该条目必须失败，且不得返回部分数据。
	entryCase := func(check, what string, mut func(*pfFile)) {
		path, err := c.build(entries)
		if err != nil {
			c.s.res(check, StatusFail, "建库失败：%s", shorten(err.Error(), 200))
			return
		}
		if err := mutate(path, mut); err != nil {
			c.s.harness(check, "构造篡改文件失败：%v", err)
			return
		}
		pf, err := openPassFile(path, c.pass)
		if err != nil {
			c.s.res(check, StatusFail, "%s：校验块未被改动，却打不开：%s", what, shorten(err.Error(), 200))
			return
		}
		defer func() { _ = pf.Close() }()
		got, gerr := pf.Get("a")
		c.expect(check, what, gerr, errPFCorrupted)
		if gerr == nil || len(got) != 0 {
			c.s.res(check+"-nodata", StatusFail, "被拒绝的读取不得返回数据，却返回了 %d 字节", len(got))
		}
	}
	entryCase("tamper-ciphertext", "翻转条目密文的一个比特", func(f *pfFile) {
		b := f.Entries["a"]
		b.Ciphertext[0] ^= 1
		f.Entries["a"] = b
	})
	entryCase("tamper-tag", "翻转条目认证标签（密文末字节）的一个比特", func(f *pfFile) {
		b := f.Entries["a"]
		b.Ciphertext[len(b.Ciphertext)-1] ^= 1
		f.Entries["a"] = b
	})
	entryCase("tamper-nonce", "翻转条目 nonce 的一个比特", func(f *pfFile) {
		b := f.Entries["a"]
		b.Nonce[0] ^= 1
		f.Entries["a"] = b
	})
	entryCase("tamper-nonce-length", "条目 nonce 被截短（库的 Open 对错误长度会 panic，必须先检查）", func(f *pfFile) {
		b := f.Entries["a"]
		b.Nonce = b.Nonce[:5]
		f.Entries["a"] = b
	})
	entryCase("tamper-swap-id", "把条目 b 的密文整条挪到 id a 下（AAD 为条目 id）", func(f *pfFile) {
		f.Entries["a"] = f.Entries["b"]
	})

	// 文件级：校验块被改动或 kdf 参数 / 盐被改动 → 无法用同一口令解开校验块 → 口令错误类（密码学上与错口令无法区分）。
	fileCase := func(check, what string, want error, mut func(*pfFile)) {
		path, err := c.build(entries)
		if err != nil {
			c.s.res(check, StatusFail, "建库失败：%s", shorten(err.Error(), 200))
			return
		}
		if err := mutate(path, mut); err != nil {
			c.s.harness(check, "构造篡改文件失败：%v", err)
			return
		}
		pf, err := openPassFile(path, c.pass)
		if pf != nil {
			_ = pf.Close()
		}
		c.expect(check, what, err, want)
	}
	fileCase("tamper-check-block", "翻转校验块密文的一个比特", errPFBadPassphrase, func(f *pfFile) { f.Check.Ciphertext[0] ^= 1 })
	fileCase("tamper-salt", "翻转盐的一个比特", errPFBadPassphrase, func(f *pfFile) { f.KDF.Salt[0] ^= 1 })
	fileCase("tamper-time", "kdf.time 在合法范围内改动（1→2）", errPFBadPassphrase, func(f *pfFile) { f.KDF.Time = 2 })
	fileCase("tamper-memory", "kdf.memory_kib 在合法范围内改动（+1）", errPFBadPassphrase, func(f *pfFile) { f.KDF.MemoryKiB++ })
	fileCase("tamper-threads", "kdf.threads 在合法范围内改动（1→2）", errPFBadPassphrase, func(f *pfFile) { f.KDF.Threads = 2 })
	fileCase("tamper-check-nonce-length", "校验块 nonce 被截短", errPFCorrupted, func(f *pfFile) { f.Check.Nonce = f.Check.Nonce[:3] })
	fileCase("tamper-version", "version 改为 2", errPFCorrupted, func(f *pfFile) { f.Version = 2 })
	fileCase("tamper-alg", `alg 改为 "argon2i"`, errPFCorrupted, func(f *pfFile) { f.KDF.Alg = "argon2i" })
}

// checkBounds：越界的 kdf 参数必须在运行 Argon2 之前被拒绝（防止被篡改成超大参数造成资源耗尽）。用 Argon2 调用计数证明，不靠墙钟。
func (c *pfChecks) checkBounds() {
	cases := []struct {
		name string
		mut  func(*pfFile)
	}{
		{"memory 超上限（4 GiB）", func(f *pfFile) { f.KDF.MemoryKiB = 4 * 1024 * 1024 }},
		{"memory 超上限（上限+1）", func(f *pfFile) { f.KDF.MemoryKiB = pfLimits.MaxMemKiB + 1 }},
		{"memory 低于下限（63 MiB）", func(f *pfFile) { f.KDF.MemoryKiB = 63 * 1024 }},
		{"time 超上限（11）", func(f *pfFile) { f.KDF.Time = 11 }},
		{"time 为 0", func(f *pfFile) { f.KDF.Time = 0 }},
		{"threads 超上限（17）", func(f *pfFile) { f.KDF.Threads = 17 }},
		{"threads 为 0", func(f *pfFile) { f.KDF.Threads = 0 }},
		{"salt 过短（8 字节）", func(f *pfFile) { f.KDF.Salt = f.KDF.Salt[:8] }},
		{"salt 过长（100 字节）", func(f *pfFile) { f.KDF.Salt = make([]byte, 100) }},
	}
	violations := 0
	for _, tc := range cases {
		path, err := c.build(nil)
		if err != nil {
			c.s.res("bounds", StatusFail, "建库失败：%s", shorten(err.Error(), 200))
			return
		}
		if err := mutate(path, tc.mut); err != nil {
			c.s.harness("bounds", "构造篡改文件失败：%v", err)
			return
		}
		before := deriveCalls.Load()
		pf, err := openPassFile(path, c.pass)
		if pf != nil {
			_ = pf.Close()
		}
		c.expect("bounds", tc.name, err, errPFCorrupted)
		if n := deriveCalls.Load() - before; n != 0 {
			violations++
			c.s.res("bounds-before-argon2", StatusFail, "%s：在拒绝之前运行了 %d 次 Argon2（应为 0）", tc.name, n)
		}
	}
	if violations == 0 {
		c.s.res("bounds-before-argon2", StatusPass, "%d 个越界用例的拒绝都发生在运行 Argon2 之前（Argon2 调用计数增量为 0）", len(cases))
	}
}

// checkMalformed：残缺文件按“损坏”报错，不 panic、不当成空库。
func (c *pfChecks) checkMalformed() {
	for _, tc := range []struct {
		name string
		data string
	}{
		{"空文件", ""},
		{"不是 JSON", "not json at all"},
		{"JSON 被截断", `{"version":1,"kdf":{"alg":"argon2id"`},
		{"缺少 kdf", `{"version":1,"entries":{}}`},
		{"JSON null", "null"},
	} {
		path := c.newPath()
		if err := os.WriteFile(path, []byte(tc.data), 0o600); err != nil {
			c.s.harness("malformed", "写文件失败：%v", err)
			return
		}
		pf, err := openPassFile(path, c.pass)
		if pf != nil {
			_ = pf.Close()
		}
		c.expect("malformed", tc.name, err, errPFCorrupted)
	}
}

// checkPerm：POSIX 上权限比 0600 更宽的文件被拒绝；Windows 没有等价的 POSIX 权限位，SKIP 并写明原因。
func (c *pfChecks) checkPerm() {
	if runtime.GOOS == "windows" {
		c.s.res("perm-0600", StatusSkip, "Windows 没有 POSIX 权限位（os.Chmod 只能切换只读属性，访问控制靠 ACL）；M2.6a 在 Windows 上需另行决定 ACL 策略")
		return
	}
	path, err := c.build(map[string][]byte{"a": makeValue(c.marker, 20)})
	if err != nil {
		c.s.res("perm-0600", StatusFail, "建库失败：%s", shorten(err.Error(), 200))
		return
	}
	st, err := os.Stat(path)
	if err != nil {
		c.s.harness("perm-0600", "stat 失败：%v", err)
		return
	}
	if p := st.Mode().Perm(); p != 0o600 {
		c.s.res("perm-0600", StatusFail, "新建文件权限为 %v，不是 0600", p)
		return
	}
	if err := os.Chmod(path, 0o644); err != nil {
		c.s.harness("perm-0600", "chmod 失败：%v", err)
		return
	}
	pf, err := openPassFile(path, c.pass)
	if pf != nil {
		_ = pf.Close()
	}
	c.expect("perm-0600", "新建文件为 0600；改成 0644 后打开", err, errPFPermissions)
}

// checkLeaks：落盘字节与全部错误文本里不得出现口令或条目值（原文 / base64 / 十六进制）。
func (c *pfChecks) checkLeaks() {
	path, err := c.build(map[string][]byte{"a": makeValue(c.marker, 200)})
	if err != nil {
		c.s.res("leak-file", StatusFail, "建库失败：%s", shorten(err.Error(), 200))
		return
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		c.s.harness("leak-file", "读文件失败：%v", err)
		return
	}
	if n, ok := containsLeak(string(raw), c.marker); ok {
		c.s.res("leak-file", StatusFail, "文件里出现了条目值（匹配 %q）", shorten(n, 20))
	} else if n, ok := containsLeak(string(raw), string(c.pass)); ok {
		c.s.res("leak-file", StatusFail, "文件里出现了口令（匹配 %q）", shorten(n, 20))
	} else {
		c.s.res("leak-file", StatusPass, "落盘的 %d 字节里没有条目值与口令（原文 / base64 / 十六进制）", len(raw))
	}
	for _, e := range c.errs {
		if n, ok := containsLeak(e, string(c.pass)); ok {
			c.s.res("leak-tamper-errors", StatusFail, "错误信息里含口令（匹配 %q）：%s", shorten(n, 20), shorten(e, 120))
			return
		}
		if n, ok := containsLeak(e, c.marker); ok {
			c.s.res("leak-tamper-errors", StatusFail, "错误信息里含条目值（匹配 %q）：%s", shorten(n, 20), shorten(e, 120))
			return
		}
	}
	c.s.res("leak-tamper-errors", StatusPass, "上述全部 %d 个错误信息里没有口令与条目值", len(c.errs))
}

// ---- 派生耗时实测 ----

// timingGrid 在规格允许的参数范围内实测完整解锁耗时（读文件 + Argon2id 派生 + 校验块解密）：
// 每个组合先预热一次，再计 runs 次，报告最小 / 中位 / 最大。结果是 INFO；kdf-target 对 recommendedKDF 给出 PASS / FAIL。
func (c *pfChecks) timingGrid(runs int) {
	type cell struct {
		p             kdfParams
		min, med, max time.Duration
		failed        bool
		failureDetail string
	}
	var cells []cell
	for _, mem := range []uint32{64, 128, 256} {
		for _, t := range []uint32{1, 2, 3} {
			for _, th := range []uint32{1, 2, 4} {
				p := kdfParams{Time: t, MemoryKiB: mem * 1024, Threads: th}
				cl := cell{p: p}
				d, err := c.timeUnlock(p, runs)
				if err != nil {
					cl.failed, cl.failureDetail = true, err.Error()
				} else {
					cl.min, cl.med, cl.max = d[0], d[len(d)/2], d[len(d)-1]
				}
				cells = append(cells, cl)
			}
		}
	}
	// 推荐参数不一定在网格里（例如以后改线程数），单独再测一次，保证 kdf-target 总有数据。
	rec := cell{p: recommendedKDF}
	if d, err := c.timeUnlock(recommendedKDF, runs); err != nil {
		rec.failed, rec.failureDetail = true, err.Error()
	} else {
		rec.min, rec.med, rec.max = d[0], d[len(d)/2], d[len(d)-1]
	}
	for _, cl := range cells {
		name := fmt.Sprintf("kdf-m%d-t%d-p%d", cl.p.MemoryKiB/1024, cl.p.Time, cl.p.Threads)
		if cl.failed {
			c.s.res(name, StatusFail, "计时失败：%s", shorten(cl.failureDetail, 200))
			continue
		}
		c.s.res(name, StatusInfo, "%s：解锁 最小 %s / 中位 %s / 最大 %s（预热 1 次 + 计时 %d 次）", cl.p, ms(cl.min), ms(cl.med), ms(cl.max), runs)
	}
	switch {
	case rec.failed:
		c.s.res("kdf-target", StatusFail, "推荐参数 %s 计时失败：%s", rec.p, shorten(rec.failureDetail, 200))
	case rec.max <= unlockBudget:
		c.s.res("kdf-target", StatusPass, "推荐参数 %s：解锁最大 %s、中位 %s，不超过 %s 目标；内存 %d MiB ≥ 64 MiB", rec.p, ms(rec.max), ms(rec.med), unlockBudget, rec.p.MemoryKiB/1024)
	default:
		c.s.res("kdf-target", StatusFail, "推荐参数 %s：解锁最大 %s、中位 %s，超过 %s 目标", rec.p, ms(rec.max), ms(rec.med), unlockBudget)
	}
}

func ms(d time.Duration) string { return d.Round(time.Millisecond).String() }

// timeUnlock 用参数 p 建一个空库，预热一次后计时 runs 次 openPassFile，返回升序的耗时。
func (c *pfChecks) timeUnlock(p kdfParams, runs int) ([]time.Duration, error) {
	path := c.newPath()
	pf, err := createPassFile(path, c.pass, p)
	if err != nil {
		return nil, err
	}
	_ = pf.Close()
	// 预热：让页面错误 / 内存分配的首次开销不计入。
	w, err := openPassFile(path, c.pass)
	if err != nil {
		return nil, err
	}
	_ = w.Close()
	out := make([]time.Duration, 0, runs)
	for i := 0; i < runs; i++ {
		start := time.Now()
		pf, err := openPassFile(path, c.pass)
		el := time.Since(start)
		if err != nil {
			return nil, err
		}
		_ = pf.Close()
		out = append(out, el)
	}
	sort.Slice(out, func(i, j int) bool { return out[i] < out[j] })
	if err := os.Remove(path); err != nil {
		return nil, err
	}
	return out, nil
}
