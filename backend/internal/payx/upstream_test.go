package payx

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
)

func writeEnvelope(t *testing.T, w http.ResponseWriter, data any) {
	t.Helper()
	raw, err := json.Marshal(data)
	if err != nil {
		t.Fatal(err)
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"code": 1, "msg": "success", "data": json.RawMessage(raw)})
}

func TestPayChannelPrefersRequestedType(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/shopApi/Shop/getUserChannel" {
			http.NotFound(w, r)
			return
		}
		writeEnvelope(t, w, []map[string]any{
			{"id": 11, "name": "微信扫码", "code": "Wxpay", "show_name": "微信", "status": 1, "custom_status": 1, "paytype": map[string]string{"name": "微信扫码"}},
			{"id": 22, "name": "支付宝电脑收款", "code": "AlipayPc", "show_name": "支付宝", "status": 1, "custom_status": 1, "paytype": map[string]string{"name": "支付宝扫码"}},
		})
	}))
	defer srv.Close()
	c := &Client{base: srv.URL, httpCli: srv.Client()}

	ch, err := c.PayChannel(context.Background(), "shop", "alipay")
	if err != nil {
		t.Fatal(err)
	}
	if ch.ID != 22 {
		t.Fatalf("alipay preference picked channel %d, want 22", ch.ID)
	}
	ch, err = c.PayChannel(context.Background(), "shop", "wxpay")
	if err != nil {
		t.Fatal(err)
	}
	if ch.ID != 11 {
		t.Fatalf("wxpay preference picked channel %d, want 11", ch.ID)
	}
}

func TestPayChannelFallsBackToSupportedChannel(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		writeEnvelope(t, w, []map[string]any{
			{"id": 33, "name": "其他通道", "code": "Other", "show_name": "其他", "status": 1, "custom_status": 1},
			{"id": 22, "name": "支付宝电脑收款", "code": "AlipayPc", "show_name": "支付宝", "status": 1, "custom_status": 1},
		})
	}))
	defer srv.Close()
	c := &Client{base: srv.URL, httpCli: srv.Client()}

	ch, err := c.PayChannel(context.Background(), "shop", "wxpay")
	if err != nil {
		t.Fatal(err)
	}
	if ch.ID != 22 {
		t.Fatalf("fallback picked channel %d, want alipay 22", ch.ID)
	}
}

func TestFetchQRCodeAlipayForm(t *testing.T) {
	var srv *httptest.Server
	var gatewayMethod, gatewaySign, gatewayBiz string
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/shopApi/Pay/payment":
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_, _ = w.Write([]byte(`<form id='alipaysubmit' action='` + srv.URL + `/alipay/gateway' method='POST'>` +
				`<input type='hidden' name='method' value='alipay.trade.page.pay'/>` +
				`<input type='hidden' name='sign' value='abc&amp;def'/>` +
				`<input type='hidden' name='biz_content' value='{"subject":"CAT-test","total_amount":"0.01"}'/>` +
				`<input type='submit' value='ok'></form>`))
		case "/alipay/gateway":
			gatewayMethod = r.Method
			if err := r.ParseForm(); err == nil {
				gatewaySign = r.PostForm.Get("sign")
				gatewayBiz = r.PostForm.Get("biz_content")
			}
			w.Header().Set("Content-Type", "text/html; charset=gbk")
			_, _ = w.Write([]byte(`<html><input type="hidden" value="https://qr.alipay.com/upx04874test" name="qrCode" id="J_qrCode" /></html>`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	c := &Client{base: srv.URL, httpCli: srv.Client()}

	qr, err := c.FetchQRCode(context.Background(), "CAT-test")
	if err != nil {
		t.Fatal(err)
	}
	if qr != "https://qr.alipay.com/upx04874test" {
		t.Fatalf("qr = %q", qr)
	}
	if gatewayMethod != http.MethodPost {
		t.Fatalf("gateway method = %s, want POST", gatewayMethod)
	}
	if gatewaySign != "abc&def" {
		t.Fatalf("sign = %q, want HTML-unescaped value", gatewaySign)
	}
	if want := `{"subject":"CAT-test","total_amount":"0.01"}`; gatewayBiz != want {
		t.Fatalf("biz_content = %q, want %q", gatewayBiz, want)
	}
}

func TestFetchQRCodeGenericCashier(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		encoded := url.PathEscape(url.PathEscape("https://pay.example.com/cashier"))
		_, _ = w.Write([]byte(`<img src="/generateQrcode.html?str=` + encoded + `">`))
	}))
	defer srv.Close()
	c := &Client{base: srv.URL, httpCli: srv.Client()}

	qr, err := c.FetchQRCode(context.Background(), "CAT-test")
	if err != nil {
		t.Fatal(err)
	}
	if qr != "https://pay.example.com/cashier" {
		t.Fatalf("qr = %q", qr)
	}
}

func TestFetchQRCodeAlipayRenewalFallback(t *testing.T) {
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/shopApi/Pay/payment":
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_, _ = w.Write([]byte(`<form action='` + srv.URL + `/alipay/gateway' method='POST'>` +
				`<input type='hidden' name='method' value='alipay.trade.page.pay'/></form>`))
		case "/alipay/gateway":
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_, _ = w.Write([]byte(`<input name="qrRenewalURL" type="hidden" value="` + srv.URL + `/standard/renewQRCode.json?payOrderId=p1" />` +
				`<input name="qrImgUrl" type="hidden" value="https://mobilecodec.alipay.com/show.htm?code=upx0fallbackimg" />`))
		case "/standard/renewQRCode.json":
			if r.Header.Get("Referer") == "" {
				t.Errorf("renewal request missing Referer")
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"qrCode":"https://qr.alipay.com/upx0renewed","qrExpirySeconds":37,"succ":true}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	c := &Client{base: srv.URL, httpCli: srv.Client()}

	qr, err := c.FetchQRCode(context.Background(), "CAT-test")
	if err != nil {
		t.Fatal(err)
	}
	if qr != "https://qr.alipay.com/upx0renewed" {
		t.Fatalf("qr = %q, want renewal qr", qr)
	}
}

func TestExtractQRCodeFromMobileCodecFallback(t *testing.T) {
	body := []byte(`<input name="qrImgUrl" type="hidden" value="https://mobilecodec.alipay.com/show.htm?code=upx0imgcode" />`)
	if qr := extractMobileQRCode(body); qr != "https://qr.alipay.com/upx0imgcode" {
		t.Fatalf("qr = %q", qr)
	}
}

func TestRefreshQRCodeUsesStoredRenewalEndpoint(t *testing.T) {
	var srv *httptest.Server
	var paymentHits, renewalHits int
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/shopApi/Pay/payment":
			paymentHits++
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_, _ = w.Write([]byte(`<form action='` + srv.URL + `/alipay/gateway' method='POST'>` +
				`<input type='hidden' name='method' value='alipay.trade.page.pay'/></form>`))
		case "/alipay/gateway":
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_, _ = w.Write([]byte(`<input name="qrCode" type="hidden" value="https://qr.alipay.com/upx0initial" />` +
				`<input name="qrRenewalURL" type="hidden" value="` + srv.URL + `/standard/renewQRCode.json?payOrderId=p1" />`))
		case "/standard/renewQRCode.json":
			renewalHits++
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"qrCode":"https://qr.alipay.com/upx0renewed","qrExpirySeconds":37,"succ":true}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	c := &Client{base: srv.URL, httpCli: srv.Client()}

	qr, err := c.FetchQRCode(context.Background(), "CAT-test")
	if err != nil {
		t.Fatal(err)
	}
	if qr != "https://qr.alipay.com/upx0initial" {
		t.Fatalf("initial qr = %q", qr)
	}
	detail, err := c.RefreshQRCodeDetails(context.Background(), "CAT-test")
	if err != nil {
		t.Fatal(err)
	}
	if detail.Code != "https://qr.alipay.com/upx0renewed" {
		t.Fatalf("renewed qr = %q", detail.Code)
	}
	if detail.ExpirySeconds != 37 {
		t.Fatalf("expiry = %d, want 37", detail.ExpirySeconds)
	}
	if paymentHits != 1 || renewalHits != 1 {
		t.Fatalf("paymentHits=%d renewalHits=%d, want 1/1", paymentHits, renewalHits)
	}
}

func TestMerchantOrderInfoParsesCardsAndToleratesResponseShape(t *testing.T) {
	authed := true
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/merchantApi/Order/orderInfo" {
			http.NotFound(w, r)
			return
		}
		if r.Header.Get("merchant-token") != "token-1" {
			authed = false
		}
		var body map[string]string
		_ = json.NewDecoder(r.Body).Decode(&body)
		if body["trade_no"] == "CAT-null" {
			writeEnvelope(t, w, map[string]any{"status": 0, "response": nil})
			return
		}
		writeEnvelope(t, w, map[string]any{
			"status": 1,
			"response": map[string]any{
				"cards": []string{"card-a", "card-b"},
			},
		})
	}))
	defer srv.Close()
	c := &Client{base: srv.URL, httpCli: srv.Client(), token: "token-1"}

	info, err := c.MerchantOrderInfo(context.Background(), "CAT-test")
	if err != nil {
		t.Fatal(err)
	}
	if !authed {
		t.Fatal("merchant-token header was not sent")
	}
	if info.Status != 1 || len(info.Cards) != 2 || info.Cards[0] != "card-a" {
		t.Fatalf("unexpected order info: %+v", info)
	}
	info, err = c.MerchantOrderInfo(context.Background(), "CAT-null")
	if err != nil {
		t.Fatal(err)
	}
	if info.Status != 0 || len(info.Cards) != 0 {
		t.Fatalf("unexpected null-response order info: %+v", info)
	}
}
