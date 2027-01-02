package cli

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"

	"connectrpc.com/connect"

	kernelv1 "github.com/xiaoapple0/duohelm/gen/go/duohelm/kernel/v1"
)

func (f *fakeKernel) ListWatchlist(_ context.Context, r *connect.Request[kernelv1.ListWatchlistRequest]) (*connect.Response[kernelv1.ListWatchlistResponse], error) {
	if err := f.record(r.Msg); err != nil {
		return nil, err
	}
	return connect.NewResponse(f.watchlist), nil
}

func (f *fakeKernel) UpdateWatchlist(_ context.Context, r *connect.Request[kernelv1.UpdateWatchlistRequest]) (*connect.Response[kernelv1.UpdateWatchlistResponse], error) {
	if err := f.record(r.Msg); err != nil {
		return nil, err
	}
	return connect.NewResponse(f.watchlistUpdate), nil
}

func TestWatchlistCommands(t *testing.T) {
	dir, fk := stateDir(t)
	run := func(args ...string) result {
		t.Helper()
		return exec(t, Env{}, append([]string{"--data-dir", dir, "watchlist"}, args...)...)
	}
	ok := func(want string, args ...string) {
		t.Helper()
		if r := run(args...); r.code != 0 || r.stderr != "" || r.stdout != want {
			t.Errorf("%v: code=%d err=%v stderr=%q stdout=%q，期望 %q", args, r.code, r.err, r.stderr, r.stdout, want)
		}
	}

	fk.watchlist = &kernelv1.ListWatchlistResponse{Symbols: []string{"510300.SH", "600000.SH"}, Limit: 100}
	ok("510300.SH\n600000.SH\n共 2/100 只\n", "list")
	fk.watchlist = &kernelv1.ListWatchlistResponse{Limit: 100}
	ok("自选名单是空的（0/100）\n", "list")

	fk.watchlistUpdate = &kernelv1.UpdateWatchlistResponse{Symbols: []string{"510300.SH", "600000.SH"}, Limit: 100, Added: []string{"600000.SH"}}
	ok("已添加: 600000.SH\n原本就在名单里: 510300.SH\n510300.SH\n600000.SH\n共 2/100 只\n", "add", "600000.SH", "510300.SH", "510300.SH")
	fk.watchlistUpdate = &kernelv1.UpdateWatchlistResponse{Limit: 100, Removed: []string{"600000.SH"}}
	ok("已删除: 600000.SH\n原本就不在名单里: 000001.SZ\n自选名单是空的（0/100）\n", "remove", "600000.SH", "000001.SZ")

	want := []*kernelv1.UpdateWatchlistRequest{
		{Add: []string{"600000.SH", "510300.SH", "510300.SH"}},
		{Remove: []string{"600000.SH", "000001.SZ"}},
	}
	var got []*kernelv1.UpdateWatchlistRequest
	for _, m := range fk.requests() {
		if req, isUpdate := m.(*kernelv1.UpdateWatchlistRequest); isUpdate {
			got = append(got, req)
		}
	}
	if len(got) != len(want) || !slices.Equal(got[0].GetAdd(), want[0].Add) || len(got[0].GetRemove()) != 0 ||
		!slices.Equal(got[1].GetRemove(), want[1].Remove) || len(got[1].GetAdd()) != 0 {
		t.Errorf("请求 = %v", got)
	}

	r := exec(t, Env{}, "--data-dir", dir, "--json", "watchlist", "remove", "600000.SH")
	var doc struct {
		Symbols []string `json:"symbols"`
		Limit   int      `json:"limit"`
		Removed []string `json:"removed"`
	}
	if err := json.Unmarshal([]byte(r.stdout), &doc); err != nil || r.code != 0 || doc.Limit != 100 || !slices.Equal(doc.Removed, []string{"600000.SH"}) {
		t.Errorf("JSON: code=%d stdout=%q err=%v", r.code, r.stdout, err)
	}

	for _, args := range [][]string{{}, {"add"}, {"remove"}, {"add", "600000.SH", " "}, {"add", ""}, {"list", "x"}, {"bogus"}} {
		before := len(fk.requests())
		if r := run(args...); r.code != 2 || r.stdout != "" || len(fk.requests()) != before {
			t.Errorf("%q: code=%d stdout=%q err=%v", args, r.code, r.stdout, r.err)
		}
	}

	fk.rpcErr = connect.NewError(connect.CodeResourceExhausted, errors.New("超过自选名单上限：当前 100 只"))
	if r := run("add", "600000.SH"); r.code != 1 || r.stdout != "" || !strings.Contains(r.err.Error(), "当前 100 只") {
		t.Errorf("内核报错: code=%d stdout=%q err=%v", r.code, r.stdout, r.err)
	}
	if r := run("list"); r.code != 1 || r.stdout != "" {
		t.Errorf("内核报错: code=%d stdout=%q err=%v", r.code, r.stdout, r.err)
	}
}
