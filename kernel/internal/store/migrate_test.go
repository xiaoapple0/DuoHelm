package store

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/fstest"
	"time"
)

func appliedVersions(t *testing.T, s *Store) []string {
	t.Helper()
	rows, err := s.DB().QueryContext(context.Background(), "SELECT version, name FROM schema_migrations ORDER BY version")
	if err != nil {
		t.Fatalf("读取 schema_migrations: %v", err)
	}
	defer func() { _ = rows.Close() }()
	var out []string
	for rows.Next() {
		var v int
		var n string
		if err := rows.Scan(&v, &n); err != nil {
			t.Fatal(err)
		}
		out = append(out, fmt.Sprintf("%04d_%s", v, n))
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

func openErr(t *testing.T, dir string, fsys fstest.MapFS) error {
	t.Helper()
	s, err := open(context.Background(), dir, options{migrations: fsys})
	if err == nil {
		_ = s.Close()
	}
	return err
}

func TestMigrationsApplyInVersionOrderAndRecord(t *testing.T) {
	fixed := time.Unix(1_700_000_000, 5)
	fsys := mig(
		"0020_second.sql", "CREATE TABLE b (x INTEGER REFERENCES a(x));", // 引用 a：必须在 0010 之后执行
		"0010_first.sql", "CREATE TABLE a (x INTEGER PRIMARY KEY);\nINSERT INTO a VALUES (1);", // 多语句
	)
	s, dir := openStore(t, options{migrations: fsys, now: func() time.Time { return fixed }})
	if got, want := strings.Join(appliedVersions(t, s), ","), "0010_first,0020_second"; got != want {
		t.Errorf("已应用 = %s，期望 %s", got, want)
	}
	if got := countRows(t, s.DB(), "a"); got != 1 {
		t.Errorf("多语句迁移的第二条应执行，a 有 %d 行", got)
	}
	var ns int64
	if err := s.DB().QueryRow("SELECT applied_at_ns FROM schema_migrations WHERE version = 10").Scan(&ns); err != nil || ns != fixed.UnixNano() {
		t.Errorf("applied_at_ns = %d (%v)，期望 %d", ns, err, fixed.UnixNano())
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}

	// 重新打开：已应用的不会重复应用（重复 CREATE TABLE 会报错）。
	s2 := openStoreAt(t, dir, options{migrations: fsys})
	if got := len(appliedVersions(t, s2)); got != 2 {
		t.Errorf("重开后已应用 %d 个，期望 2", got)
	}
}

func TestMigrationsIgnoreNonSQLFiles(t *testing.T) {
	fsys := mig(
		"README.md", "# 说明",
		"0001_init.sql", "CREATE TABLE t (x);",
		"notes.txt", "x",
		"0002_bad.sql.bak", "this is not sql",
		".gitkeep", "",
	)
	fsys["subdir/0003_nested.sql"] = &fstest.MapFile{Data: []byte("not sql either")} // 子目录里的内容不属于迁移集
	s, _ := openStore(t, options{migrations: fsys})
	if got, want := strings.Join(appliedVersions(t, s), ","), "0001_init"; got != want {
		t.Errorf("已应用 = %s，期望只有 %s", got, want)
	}
}

func TestMigrationsRejectInvalidSet(t *testing.T) {
	cases := map[string]fstest.MapFS{
		"名称不合规（无版本）":     mig("init.sql", "CREATE TABLE t (x);"),
		"版本不是四位":         mig("001_init.sql", "CREATE TABLE t (x);"),
		"名称含大写":          mig("0001_Init.sql", "CREATE TABLE t (x);"),
		"名称为空":           mig("0001_.sql", "CREATE TABLE t (x);"),
		"版本 0000":        mig("0000_init.sql", "CREATE TABLE t (x);"),
		"扩展名大写（不得被静默忽略）": mig("0001_init.SQL", "CREATE TABLE t (x);"),
		"只有扩展名":          mig(".sql", "CREATE TABLE t (x);"),
		"版本重复":           mig("0001_a.sql", "CREATE TABLE a (x);", "0001_b.sql", "CREATE TABLE b (x);"),
		"内容为空":           mig("0001_init.sql", " \n\t"),
		"以目录形式出现":        {"0001_dir.sql/inner.txt": &fstest.MapFile{Data: []byte("x")}},
	}
	for name, fsys := range cases {
		t.Run(name, func(t *testing.T) {
			err := openErr(t, sandboxDir(t), fsys)
			if !errors.Is(err, ErrInvalidMigration) {
				t.Errorf("err = %v，期望 ErrInvalidMigration", err)
			}
		})
	}
}

// 迁移中途失败：该迁移整体回滚（含它前面成功的语句）、不记入 schema_migrations，后续迁移不执行，之前的迁移保留。
func TestMigrationFailureRollsBackThatMigrationAndStops(t *testing.T) {
	dir := sandboxDir(t)
	fsys := mig(
		"0001_ok.sql", "CREATE TABLE ok (x);",
		"0002_broken.sql", "CREATE TABLE half (x);\nINSERT INTO half VALUES (1);\nINSERT INTO no_such_table VALUES (1);",
		"0003_never.sql", "CREATE TABLE never (x);",
	)
	err := openErr(t, dir, fsys)
	if err == nil || !strings.Contains(err.Error(), "0002_broken") {
		t.Fatalf("Open 应因 0002 失败并指出迁移名: %v", err)
	}

	// 用只含 0001 的迁移集重开，检查失败遗留的状态。
	s := openStoreAt(t, dir, options{migrations: mig("0001_ok.sql", "CREATE TABLE ok (x);")})
	if got, want := strings.Join(appliedVersions(t, s), ","), "0001_ok"; got != want {
		t.Errorf("已应用 = %s，期望只有 %s", got, want)
	}
	for _, tbl := range []string{"half", "never"} {
		if tableExists(t, s.DB(), tbl) {
			t.Errorf("表 %s 不应存在：失败的迁移必须整体回滚，后续迁移不得执行", tbl)
		}
	}
}

func TestOpenRefusesDatabaseWithHigherVersion(t *testing.T) {
	dir := sandboxDir(t)
	newer := mig("0001_a.sql", "CREATE TABLE a (x);", "0002_b.sql", "CREATE TABLE b (x);")
	if err := openErr(t, dir, newer); err != nil {
		t.Fatal(err)
	}

	older := mig("0001_a.sql", "CREATE TABLE a (x);", "0003_c.sql", "CREATE TABLE c (x);")
	err := openErr(t, dir, older)
	// 0002 在数据库里已应用但本程序的迁移集里没有，且 0002 < 0003：这是“不一致”而不是“更高版本”。
	if !errors.Is(err, ErrMigrationConflict) {
		t.Errorf("未知的较低版本 err = %v，期望 ErrMigrationConflict", err)
	}

	onlyFirst := mig("0001_a.sql", "CREATE TABLE a (x);")
	err = openErr(t, dir, onlyFirst)
	if !errors.Is(err, ErrSchemaTooNew) {
		t.Fatalf("更高版本 err = %v，期望 ErrSchemaTooNew", err)
	}
	// 拒绝时不得应用任何迁移：用含更多迁移的老集合再开一次，0003 不应出现。
	s := openStoreAt(t, dir, options{migrations: newer})
	if got, want := strings.Join(appliedVersions(t, s), ","), "0001_a,0002_b"; got != want {
		t.Errorf("已应用 = %s，期望 %s（被拒绝的打开不得改变数据库）", got, want)
	}
	if tableExists(t, s.DB(), "c") {
		t.Error("被拒绝的打开不应应用 0003")
	}
}

func TestOpenRefusesRenamedMigration(t *testing.T) {
	dir := sandboxDir(t)
	if err := openErr(t, dir, mig("0001_a.sql", "CREATE TABLE a (x);")); err != nil {
		t.Fatal(err)
	}
	err := openErr(t, dir, mig("0001_renamed.sql", "CREATE TABLE a (x);"))
	if !errors.Is(err, ErrMigrationConflict) {
		t.Errorf("同版本不同名 err = %v，期望 ErrMigrationConflict", err)
	}
}

// 迁移编号预先分配，合入顺序不一定递增：低于已应用最高版本、但尚未应用的迁移也要应用。
func TestMigrationsApplyLateLowerVersion(t *testing.T) {
	dir := sandboxDir(t)
	if err := openErr(t, dir, mig("0030_late.sql", "CREATE TABLE late (x);")); err != nil {
		t.Fatal(err)
	}
	s := openStoreAt(t, dir, options{migrations: mig(
		"0010_early.sql", "CREATE TABLE early (x);",
		"0030_late.sql", "CREATE TABLE late (x);",
	)})
	if got, want := strings.Join(appliedVersions(t, s), ","), "0010_early,0030_late"; got != want {
		t.Errorf("已应用 = %s，期望 %s", got, want)
	}
}

// 两个迁移目录里的每个 .sql 文件都要在同目录 README.md 的编号分配表里登记。
func TestMigrationFilesAreRegisteredInReadme(t *testing.T) {
	checked := 0
	for _, dir := range []string{"migrations", "marketmigrations"} {
		readme, err := os.ReadFile(filepath.Join(dir, "README.md"))
		if err != nil {
			t.Fatalf("%s: %v", dir, err)
		}
		entries, err := os.ReadDir(dir)
		if err != nil {
			t.Fatalf("%s: %v", dir, err)
		}
		for _, e := range entries {
			if !strings.EqualFold(filepath.Ext(e.Name()), ".sql") {
				continue
			}
			checked++
			if !strings.Contains(string(readme), e.Name()) {
				t.Errorf("%s/%s 没有登记在 %s/README.md 里", dir, e.Name(), dir)
			}
		}
	}
	if checked == 0 {
		t.Fatal("一个 .sql 文件都没有检查到，检查没有生效")
	}
}

func TestMigrationsEnforceForeignKeys(t *testing.T) {
	// foreign_keys=ON 在迁移事务里同样生效：违反外键的迁移失败。
	err := openErr(t, sandboxDir(t), mig("0001_fk.sql",
		"CREATE TABLE p (id INTEGER PRIMARY KEY);\nCREATE TABLE c (pid INTEGER REFERENCES p(id));\nINSERT INTO c VALUES (42);"))
	if err == nil || !strings.Contains(strings.ToLower(err.Error()), "foreign key") {
		t.Errorf("违反外键的迁移应失败: %v", err)
	}
}
