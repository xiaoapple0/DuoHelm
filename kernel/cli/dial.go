package cli

import (
	"bytes"
	"encoding/json"
	"io"
	"time"

	"github.com/spf13/cobra"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"

	"github.com/xiaoapple0/duohelm/kernel/client"
)

// rpcTimeout 是一元调用的超时（经 context 控制：客户端的 http.Client 没有整体超时，否则会切断服务端流）。
const rpcTimeout = 10 * time.Second

// dial 读取状态文件并连接内核，客户端类型固定为 cli。错误已被 kernel/client 分类，ExitCode 据此得到 3。
func (g *globals) dial(cmd *cobra.Command, env *Env) (*client.Client, error) {
	if err := g.checkDataDir(cmd); err != nil {
		return nil, err
	}
	return client.Dial(cmd.Context(), client.Options{DataDir: g.dataDir, ClientType: client.TypeCLI, Clock: env.Clock})
}

// writeJSON 把 protobuf 消息按 protojson（UseProtoNames、EmitUnpopulated）写成一个缩进的 JSON 文档。
// protojson 会故意随机化空白以防止调用方依赖字节级输出，这里经 json.Indent 规整成确定的两空格缩进。
func writeJSON(w io.Writer, m proto.Message) error {
	raw, err := protojson.MarshalOptions{UseProtoNames: true, EmitUnpopulated: true}.Marshal(m)
	if err != nil {
		return err
	}
	var buf struct{ b bytes.Buffer }
	if err := json.Indent(&buf.b, raw, "", "  "); err != nil {
		return err
	}
	buf.b.WriteByte('\n')
	_, err = w.Write(buf.b.Bytes())
	return err
}
