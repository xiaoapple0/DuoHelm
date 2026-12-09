package scheduler

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"time"

	"github.com/xiaoapple0/duohelm/kernel/internal/scheduler/civil"
)

// specVersion 是任务规格 JSON 的版本。读取时遇到其他版本一律报错（未知不等于兼容）。
const specVersion = 1

// 触发器与错过补偿策略在 JSON 里的类型标签。
const (
	triggerTradingDayAt = "trading_day_at"
	triggerOnce         = "once"
	misfireSkip         = "skip"
	misfireRunUntil     = "run_until"
)

// specDoc 是存入 sched_task.spec 的任务规格 JSON。id 与 enabled 只存在于表的列里，不进 JSON，
// 避免同一事实有两份真相源而互相漂移；读取时由列与 JSON 共同还原 Task。
type specDoc struct {
	V       int        `json:"v"`
	Handler string     `json:"handler"`
	Trigger triggerDoc `json:"trigger"`
	Misfire misfireDoc `json:"misfire"`
}

type triggerDoc struct {
	Type     string  `json:"type"`
	Exchange string  `json:"exchange,omitempty"`
	At       *todDoc `json:"at,omitempty"`      // trading_day_at：上海时区的时刻
	OnceAt   string  `json:"once_at,omitempty"` // once：UTC 的 RFC3339Nano
}

type misfireDoc struct {
	Type     string  `json:"type"`
	Deadline *todDoc `json:"deadline,omitempty"` // run_until
}

// todDoc 的三个字段都是指针：缺字段（nil 或 null）必须报错，不能像普通 int 那样悄悄当成 0 而改变触发时刻。
type todDoc struct {
	Hour   *int `json:"hour"`
	Minute *int `json:"minute"`
	Second *int `json:"second"`
}

func newTodDoc(t civil.TimeOfDay) *todDoc {
	return &todDoc{Hour: &t.Hour, Minute: &t.Minute, Second: &t.Second}
}

// value 返回时刻；任一字段缺失时报错。取值范围由随后的 Task.Validate 检查。
func (d todDoc) value(field string) (civil.TimeOfDay, error) {
	if d.Hour == nil || d.Minute == nil || d.Second == nil {
		return civil.TimeOfDay{}, fmt.Errorf("%s 必须同时有 hour、minute、second", field)
	}
	return civil.TimeOfDay{Hour: *d.Hour, Minute: *d.Minute, Second: *d.Second}, nil
}

// encodeSpec 把（已通过 Validate 的）任务规格编码成 JSON。Once.At 统一换算到 UTC 再按 RFC3339Nano 编码：
// 同一时刻总是得到相同的字节，且不受 UnixNano 的年份范围限制；超出 RFC 3339 年份范围（0000–9999）时返回错误。
func encodeSpec(t Task) ([]byte, error) {
	doc := specDoc{V: specVersion, Handler: t.Handler}
	switch tr := t.Trigger.(type) {
	case TradingDayAt:
		doc.Trigger = triggerDoc{Type: triggerTradingDayAt, Exchange: tr.Exchange, At: newTodDoc(tr.At)}
	case Once:
		at, err := tr.At.UTC().MarshalText()
		if err != nil {
			return nil, fmt.Errorf("编码 Once.At: %w", err)
		}
		doc.Trigger = triggerDoc{Type: triggerOnce, OnceAt: string(at)}
	default:
		return nil, fmt.Errorf("不支持的触发器类型 %T", t.Trigger)
	}
	switch m := t.Misfire.(type) {
	case MisfireSkip:
		doc.Misfire = misfireDoc{Type: misfireSkip}
	case MisfireRunUntil:
		doc.Misfire = misfireDoc{Type: misfireRunUntil, Deadline: newTodDoc(m.Deadline)}
	default:
		return nil, fmt.Errorf("不支持的补偿策略类型 %T", t.Misfire)
	}
	return json.Marshal(doc)
}

// decodeSpec 严格解码任务规格并与列里的 id、enabled 合成 Task，最后再跑一遍 Task.Validate。
// 未知字段、未知类型标签、类型不匹配的字段、多余的尾部内容、版本不符、规格不合法、不是规范形式的字节都是错误：
// 读取失败意味着“未知”，不能当作“空”或“没有该任务”。
func decodeSpec(id string, enabled bool, raw []byte) (Task, error) {
	var doc specDoc
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&doc); err != nil {
		return Task{}, fmt.Errorf("解析规格 JSON: %w", err)
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return Task{}, errors.New("规格 JSON 后有多余内容")
	}
	if doc.V != specVersion {
		return Task{}, fmt.Errorf("不支持的规格版本 %d（只支持 %d）", doc.V, specVersion)
	}
	t := Task{ID: id, Handler: doc.Handler, Enabled: enabled}
	switch doc.Trigger.Type {
	case triggerTradingDayAt:
		if doc.Trigger.At == nil || doc.Trigger.OnceAt != "" {
			return Task{}, errors.New("trading_day_at 触发器必须有 at 且不得有 once_at")
		}
		at, err := doc.Trigger.At.value("at")
		if err != nil {
			return Task{}, err
		}
		t.Trigger = TradingDayAt{Exchange: doc.Trigger.Exchange, At: at}
	case triggerOnce:
		if doc.Trigger.OnceAt == "" || doc.Trigger.At != nil || doc.Trigger.Exchange != "" {
			return Task{}, errors.New("once 触发器必须有 once_at 且不得有 exchange、at")
		}
		var at time.Time
		if err := at.UnmarshalText([]byte(doc.Trigger.OnceAt)); err != nil {
			return Task{}, fmt.Errorf("解析 once_at: %w", err)
		}
		t.Trigger = Once{At: at}
	default:
		return Task{}, fmt.Errorf("未知的触发器类型 %q", doc.Trigger.Type)
	}
	switch doc.Misfire.Type {
	case misfireSkip:
		if doc.Misfire.Deadline != nil {
			return Task{}, errors.New("skip 补偿策略不得有 deadline")
		}
		t.Misfire = MisfireSkip{}
	case misfireRunUntil:
		if doc.Misfire.Deadline == nil {
			return Task{}, errors.New("run_until 补偿策略必须有 deadline")
		}
		deadline, err := doc.Misfire.Deadline.value("deadline")
		if err != nil {
			return Task{}, err
		}
		t.Misfire = MisfireRunUntil{Deadline: deadline}
	default:
		return Task{}, fmt.Errorf("未知的补偿策略类型 %q", doc.Misfire.Type)
	}
	if err := t.Validate(); err != nil {
		return Task{}, fmt.Errorf("规格不合法: %w", err)
	}
	// 规范形式比对：encoding/json 对键名大小写不敏感、重复键取最后一个、容忍空白与键序差异，
	// 这些写法都不是本包写出的字节。把解码结果按写入时的同一编码重新编码，与原始字节不一致就拒绝，
	// 这样任何非规范写法（大小写变体、重复键、多余空白、键序不同）一律 fail-closed。
	canonical, err := encodeSpec(t)
	if err != nil {
		return Task{}, fmt.Errorf("重新编码规格: %w", err)
	}
	if !bytes.Equal(canonical, raw) {
		return Task{}, errors.New("规格 JSON 不是本包写出的规范形式（键名大小写、重复键、空白或键序异常）")
	}
	return t, nil
}
