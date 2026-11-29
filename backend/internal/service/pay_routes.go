// pay_routes.go 易支付兼容协议端点：/submit.php（验签建单+直出收银台页）、/mapi.php（JSON下单）、/api.php（查单）。
package service

import (
	"context"
	"encoding/json"
	"strings"

	"github.com/cyi-cc/fun"

	"github.com/cyi-cc/cyi-box/backend/internal/payx"
	"github.com/cyi-cc/cyi-box/backend/internal/store"
)

// paySubmitHandler GET/POST /submit.php：验签建单后 302 到支付收银台（PRG，刷新安全）。
func PaySubmitHandler(st *store.Store, up *payx.Client) fun.RouteHandler {
	return func(c *fun.RouteCtx) error {
		order, err := epayCreateOrder(c, st, up, false)
		if err != nil {
			return epayFail(c, err)
		}
		c.RequestCtx.Redirect(orderJumpURL(c, order), 302)
		return nil
	}
}

// payMapiHandler GET/POST /mapi.php：验签建单。
// 按易支付 V1 默认只返回二维码内容 qrcode；jump=1 是扩展参数，才改返收银台 payurl。
func PayMapiHandler(st *store.Store, up *payx.Client) fun.RouteHandler {
	return func(c *fun.RouteCtx) error {
		order, err := epayCreateOrder(c, st, up, strings.TrimSpace(c.Param("jump")) != "1")
		if err != nil {
			return epayFail(c, err)
		}
		resp := map[string]any{
			"code": 1, "msg": "success",
			"trade_no":     order.TradeNo,
			"out_trade_no": order.OutTradeNo,
			"type":         order.Channel,
			"name":         order.Subject,
			"money":        fenToYuan(order.Money),
		}
		if order.Qrcode != "" && strings.TrimSpace(c.Param("jump")) != "1" {
			resp["qrcode"] = order.Qrcode
		} else {
			resp["payurl"] = orderJumpURL(c, order)
		}
		return epayJSON(c, resp)
	}
}

// PayApiHandler GET/POST /api.php：act=order 查单（pid+key 验签）。
func PayApiHandler(st *store.Store) fun.RouteHandler {
	return func(c *fun.RouteCtx) error {
		act := strings.TrimSpace(c.Param("act"))
		pidStr := strings.TrimSpace(c.Param("pid"))
		key := strings.TrimSpace(c.Param("key"))
		merPid, merKey, err := payMerchant(st)
		if err != nil || pidStr != merPid || key != merKey {
			return epayJSON(c, map[string]any{"code": -1, "msg": "商户校验失败"})
		}
		if act != "order" {
			return epayJSON(c, map[string]any{"code": -1, "msg": "不支持的 act"})
		}
		tradeNo := strings.TrimSpace(c.Param("trade_no"))
		outNo := strings.TrimSpace(c.Param("out_trade_no"))
		var order struct {
			TradeNo    string
			OutTradeNo string
			Subject    string
			Money      int64
			Status     int64
		}
		if tradeNo != "" {
			r, err := st.Q().GetPayOrderByTradeNo(context.Background(), tradeNo)
			if err != nil {
				return epayJSON(c, map[string]any{"code": -1, "msg": "订单不存在"})
			}
			order.TradeNo, order.OutTradeNo, order.Subject = r.TradeNo, r.OutTradeNo, r.Subject
			order.Money, order.Status = r.Money, r.Status
		} else if outNo != "" {
			r, err := st.Q().GetPayOrderByOutNo(context.Background(), outNo)
			if err != nil {
				return epayJSON(c, map[string]any{"code": -1, "msg": "订单不存在"})
			}
			order.TradeNo, order.OutTradeNo, order.Subject = r.TradeNo, r.OutTradeNo, r.Subject
			order.Money, order.Status = r.Money, r.Status
		} else {
			return epayJSON(c, map[string]any{"code": -1, "msg": "请传入 out_trade_no 或 trade_no"})
		}
		status := int64(0)
		if order.Status == payStatusPaid {
			status = 1
		}
		return epayJSON(c, map[string]any{
			"code": 1, "msg": "查询订单号成功",
			"trade_no":     order.TradeNo,
			"out_trade_no": order.OutTradeNo,
			"name":         order.Subject,
			"money":        fenToYuan(order.Money),
			"status":       status,
		})
	}
}

// epayOrderResult 建单结果（submit/mapi 共用）。
type epayOrderResult struct {
	TradeNo    string
	OutTradeNo string
	Channel    string
	Subject    string
	Money      int64
	Payurl     string
	Qrcode     string
}

// epayCreateOrder submit/mapi 共用下单逻辑：参数校验 → 验签 → 幂等建单。
func epayCreateOrder(c *fun.RouteCtx, st *store.Store, up *payx.Client, needQR bool) (epayOrderResult, error) {
	var out epayOrderResult
	pid := strings.TrimSpace(c.Param("pid"))
	merPid, merKey, err := payMerchant(st)
	if err != nil || merPid == "" {
		return out, errParam("商户未配置")
	}
	if pid == "" || pid != merPid {
		return out, errParam("PID 参数错误")
	}
	channel := strings.TrimSpace(c.Param("type"))
	if channel == "" {
		channel = "wxpay"
	}
	if channel != "wxpay" && channel != "alipay" {
		return out, errParam("当前仅支持微信支付（wxpay）或支付宝（alipay）")
	}
	outTradeNo := strings.TrimSpace(c.Param("out_trade_no"))
	if outTradeNo == "" || len(outTradeNo) > 64 {
		return out, errParam("商户订单号 out_trade_no 需为 1-64 位")
	}
	subject := strings.TrimSpace(c.Param("name"))
	if subject == "" || len(subject) > 100 {
		return out, errParam("商品名称 name 需为 1-100 个字符")
	}
	money, err := yuanToFen(c.Param("money"))
	if err != nil || money <= 0 || money > payMaxFen {
		return out, errParam("订单金额非法（0-2000 元）")
	}
	notifyURL := strings.TrimSpace(c.Param("notify_url"))
	returnURL := strings.TrimSpace(c.Param("return_url"))
	for _, u := range []string{notifyURL, returnURL} {
		if u != "" && !strings.HasPrefix(u, "http://") && !strings.HasPrefix(u, "https://") {
			return out, errParam("notify_url / return_url 须为合法 URL")
		}
	}
	if !epayVerify(c.Data, merKey, strings.TrimSpace(c.Param("sign"))) {
		return out, errParam("签名验证失败")
	}
	order, err := createPayOrder(st, up, createPayOrderIn{
		OutTradeNo: outTradeNo, Channel: channel, Subject: subject,
		Money: money, NotifyURL: notifyURL, ReturnURL: returnURL,
		ClientIP: firstNonEmpty(strings.TrimSpace(c.Param("clientip")), c.RequestCtx.RemoteIP().String()),
		NeedQR:   needQR,
	})
	if err != nil {
		return out, err
	}
	out.TradeNo, out.OutTradeNo, out.Channel = order.TradeNo, order.OutTradeNo, order.Channel
	out.Subject, out.Money, out.Payurl, out.Qrcode = order.Subject, order.Money, order.Payurl, order.Qrcode
	return out, nil
}

// orderJumpURL 易支付 payurl：优先上游官方收银台。上游页由支付宝/catfk 自己渲染并续码，
// 不经过本服务器代理抓码，扫码链路最快也最稳定；异常空值才回退本地收银台。
func orderJumpURL(c *fun.RouteCtx, order epayOrderResult) string {
	if order.Payurl != "" {
		return order.Payurl
	}
	return requestBase(c.RequestCtx) + "/cashier.php?trade_no=" + order.TradeNo
}

func firstNonEmpty(v, fallback string) string {
	if v != "" {
		return v
	}
	return fallback
}

func epayJSON(c *fun.RouteCtx, obj map[string]any) error {
	raw, err := json.Marshal(obj)
	if err != nil {
		return err
	}
	c.RequestCtx.Response.Header.Set("Content-Type", "application/json; charset=utf-8")
	c.RequestCtx.Response.Header.Set("Cache-Control", "no-store")
	c.RequestCtx.Write(raw)
	return nil
}

func epayFail(c *fun.RouteCtx, err error) error {
	return epayJSON(c, map[string]any{"code": 0, "msg": err.Error()})
}

func errParam(msg string) error { return fun.Error(4001, msg) }
