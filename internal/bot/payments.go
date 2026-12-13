package bot

import (
	"bytes"
	"encoding/json"
	"io"
	"math"
	"net/http"
	"strings"
	"time"

	"github.com/Liwyd/mit-seller/internal/db"
	"github.com/Liwyd/mit-seller/internal/panels"
	"github.com/Liwyd/mit-seller/internal/php"
	"github.com/Liwyd/mit-seller/internal/tg"
)

// jmap is a decoded JSON object with PHP-ish accessors.
type jmap map[string]any

func (m jmap) isset(k string) bool { v, ok := m[k]; return ok && v != nil }
func (m jmap) s(k string) string   { return panels.Out(m).S(k) }
func (m jmap) json() string {
	b, _ := json.Marshal(map[string]any(m))
	if m == nil {
		return "null"
	}
	return string(b)
}

var httpc = &http.Client{Timeout: 20 * time.Second}

func getJSON(url string, headers map[string]string) jmap {
	req, err := http.NewRequest("GET", url, nil)
	if err != nil {
		return nil
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	res, err := httpc.Do(req)
	if err != nil {
		return nil
	}
	defer res.Body.Close()
	b, _ := io.ReadAll(io.LimitReader(res.Body, 8<<20))
	d := json.NewDecoder(bytes.NewReader(b))
	d.UseNumber()
	var m map[string]any
	if d.Decode(&m) != nil {
		return nil
	}
	return m
}

type rates struct{ USD, TRX int64 }

// tronRate is tronratee(): toman price of USDT (Wallex) and TRX (DIA).
func tronRate() rates {
	var r rates
	tron := getJSON("https://api.diadata.org/v1/assetQuotation/Tron/0x0000000000000000000000000000000000000000", nil)
	usd := getJSON("https://api.wallex.ir/v1/markets", nil)
	if res, ok := usd["result"].(map[string]any); ok {
		if sym, ok := res["symbols"].(map[string]any); ok {
			if u, ok := sym["USDTTMN"].(map[string]any); ok {
				if st, ok := u["stats"].(map[string]any); ok {
					r.USD = php.Intval(panels.Out(st).S("lastPrice"))
				}
			}
		}
	}
	price := php.Floatval(tron.s("Price"))
	r.TRX = php.FloatToInt(price * float64(r.USD))
	return r
}

// nowPayments is functions.php nowPayments().
func (b *Bot) nowPayments(endpoint string, amount float64, orderID, desc string) jmap {
	body, _ := json.Marshal(map[string]any{
		"price_amount": amount, "price_currency": "usd", "pay_currency": "trx", "order_id": orderID,
		"order_description": desc, "ipn_callback_url": "https://" + b.Cfg.Domain + "/payment/nowpayments/back.php",
	})
	req, _ := http.NewRequest("POST", "https://api.nowpayments.io/v1/"+endpoint, bytes.NewReader(body))
	req.Header.Set("x-api-key", b.DB.PaySetting("apinowpayment"))
	req.Header.Set("Content-Type", "application/json")
	cl := &http.Client{Timeout: 8 * time.Second}
	res, err := cl.Do(req)
	if err != nil {
		return nil
	}
	defer res.Body.Close()
	raw, _ := io.ReadAll(res.Body)
	var m map[string]any
	d := json.NewDecoder(bytes.NewReader(raw))
	d.UseNumber()
	if d.Decode(&m) != nil {
		return nil
	}
	return m
}

// paymentStatus is StatusPayment().
func (b *Bot) paymentStatus(id string) jmap {
	return getJSON("https://api.nowpayments.io/v1/payment/"+id, map[string]string{"x-api-key": b.DB.PaySetting("apinowpayment")})
}

// DirectPayment is functions.php DirectPayment(): credits a confirmed
// payment, or — when the payment was for a pending purchase — creates and
// delivers that service. A payment tagged for a renewal or an extra-volume
// purchase is credited to the wallet and then spent on that, see
// serveAfterPayment. ctx may be nil (cron, autopay, payment callbacks).
//
// The bool is whether the money or the service actually moved. It is the
// only thing callers may mark a payment paid on: reporting success when the
// panel refused to create the service is what leaves a customer credited
// nothing while the admin is told the payment went through.
func (b *Bot) DirectPayment(orderID string, ctx *Ctx) (applied bool) {
	c := ctx
	if c == nil {
		c = b.systemCtx()
	}
	d := b.DB
	setting := d.Setting()
	c.setting = setting
	rep := d.Select("Payment_report", "*", "id_order", orderID)
	buyer := d.Select("user", "*", "id", rep.S("id_user"))
	parts := strings.Split(rep.S("invoice"), "|")
	if parts[0] == "getconfigafterpay" && len(parts) > 1 {
		inv := d.One("SELECT * FROM invoice WHERE username = ? AND id_user = ? AND Status = 'unpaid' LIMIT 1", parts[1], buyer.S("id"))
		if inv == nil {
			return false
		}
		userAc := inv.S("username")
		panel := d.Select("marzban_panel", "*", "name_panel", inv.S("Service_location"))
		if panel == nil {
			// The invoice is bound to a panel that is no longer configured (the
			// panel row was deleted, or the invoice was never moved after it).
			// Going on with an empty panel name would ask the panel layer to
			// create a user against nothing and answer the generic "Panel Not
			// Found", after which the customer is charged an error and every
			// retry repeats it. Record what is actually wrong, leave the receipt
			// waiting for the admin to repair the invoice, and move nothing.
			missing := inv.S("Service_location")
			b.Log.Printf("payment %s: invoice %s is bound to panel %q, which is not configured", orderID, inv.S("id_invoice"), missing)
			d.Update("Payment_report", "dec_not_confirmed", "پنل سرویس پیدا نشد: "+missing, "id_order", rep.S("id_order"))
			return false
		}
		var expire int64
		if php.Intval(inv.S("Service_time")) != 0 {
			expire = php.PlusDaysUnix(inv.S("Service_time"))
		}
		before := userAc
		userAc, out := c.createService(panel.S("name_panel"), userAc, expire, php.Floatval(inv.S("Volume"))*math.Pow(1024, 3), false, func(name string) error {
			return b.renamePendingUsername(inv.S("id_invoice"), buyer.S("id"), before, name)
		})
		if !out.Isset("username") {
			c.sendHTML(buyer.S("id"), T("users.sell.ErrorConfig"), c.kbMainFor(buyer.S("id")))
			msg := sprintf("users.buy.errorInCreate", out.MsgJSON(), buyer.S("id"), buyer.S("username"))
			for _, a := range d.AdminIDs() {
				c.sendHTML(a, msg, nil)
				d.Step("home", a)
			}
			return false
		}
		inv.Set("username", userAc)
		c.usernameNotice(buyer.S("id"), before, userAc)
		c.deliverAfterPayment(inv.S("id_user"), panel, out, userAc, inv.S("name_product"), inv.S("Service_time"), inv.S("Volume"), inv.S("id_invoice"))

		price := inv.F("price_product")
		discounted := false
		var pricediscount float64
		dis := strings.Split(buyer.S("Processing_value_four"), "_")
		if dis[0] == "dis" && len(dis) > 1 {
			sd := d.Select("DiscountSell", "*", "codeDiscount", dis[1])
			bumpDiscountUse(d, dis[1])
			d.Exec("INSERT INTO Giftcodeconsumed (id_user,code) VALUES (?,?)", buyer.S("id"), dis[1])
			pricediscount = discountedPrice(price, sd.F("price"))
			discounted = true
			if ch := setting.S("Channel_Report"); ch != "" {
				b.TG.Call("sendMessage", map[string]any{"chat_id": ch, "text": sprintf("users.Report.discountused", buyer.S("username"), buyer.S("id"), dis[1])})
			}
			// consumed: do not apply it again to a later purchase
			d.Update("user", "Processing_value_four", "0", "id", buyer.S("id"))
		}
		base := price
		if discounted {
			base = pricediscount
		}
		c.payCommission(buyer, base)
		// one statement, so two concurrent approvals cannot lose an update
		d.Exec("UPDATE user SET Balance = GREATEST(Balance - ?, 0) WHERE id = ?", price, buyer.S("id"))
		now := d.Select("user", "Balance", "id", inv.S("id_user")).S("Balance")
		if ch := setting.S("Channel_Report"); ch != "" {
			b.TG.Call("sendMessage", map[string]any{"chat_id": ch, "parse_mode": "HTML",
				"text": sprintf("users.Report.reportbuyafterpay", inv.S("username"), inv.S("price_product"), inv.S("Volume"), inv.S("id_user"), buyer.S("number"), inv.S("Service_location"), nfs(now), buyer.S("username"))})
		}
		d.Update("invoice", "status", "active", "id_invoice", inv.S("id_invoice"))
		if rep.S("Payment_Method") == "cart to cart" {
			d.Update("invoice", "Status", "active", "id_invoice", inv.S("id_invoice"))
		}
		return true
	}
	// one statement, so two concurrent approvals cannot lose an update
	d.Exec("UPDATE user SET Balance = Balance + ? WHERE id = ?", php.Intval(rep.S("price")), rep.S("id_user"))
	d.Update("Payment_report", "payment_Status", "paid", "id_order", rep.S("id_order"))
	if rep.S("Payment_Method") == "cart to cart" && c.callbackQueryID != "" {
		b.TG.AnswerCallback(c.callbackQueryID, T("users.moeny.acceptedcart"), true)
	}
	if len(parts) == 3 && (parts[0] == tagRenew || parts[0] == tagExtraVolume) {
		// The money is in the wallet and the receipt is paid, whatever happens
		// next: a failure below leaves it there for the customer to spend, so
		// the payment counts as applied either way.
		b.serveAfterPayment(c, rep, buyer, parts[0], parts[1], parts[2])
		return true
	}
	if r := c.sendHTML(rep.S("id_user"), sprintf("users.moeny.Charged.", php.NumberFormat(rep.F("price"), 0), rep.S("id_order")), nil); !r.OK {
		b.Log.Printf("payment %s: charged %s but the confirmation failed for chat %s: %s", orderID, rep.S("price"), rep.S("id_user"), r.Description)
	}
	return true
}

// serveAfterPayment spends a payment that was made to renew a service or buy
// extra volume, now that the payment has been credited to the buyer's wallet.
//
// It runs the same renewal or extra-volume purchase the wallet button does, at
// today's price: the amount paid is only what the wallet was short by when the
// customer started, and a product's price (or the Extra_volume rate) may have
// changed since. The invoice must still be the buyer's, the panel and the
// product must still exist, and the wallet must still cover the price.
//
// When anything is wrong the money simply stays in the wallet. The customer is
// told it is there and can try again from the wallet, and the admins are told
// why. renewService and addExtraVolume give the price back when the panel
// refuses, but only a Mit panel says so; the other panel types are not asked
// whether they accepted the change, as in the wallet button.
func (b *Bot) serveAfterPayment(c *Ctx, rep, buyer db.Row, kind, svc, arg string) {
	uid := rep.S("id_user")
	var err error
	failed, adminFailed := "users.moeny.renew_failed_wallet", "users.moeny.renew_failed_admin"
	if kind == tagRenew {
		err = b.renewAfterPayment(c, uid, buyer.S("username"), svc, arg)
	} else {
		failed, adminFailed = "users.moeny.extra_failed_wallet", "users.moeny.extra_failed_admin"
		err = b.extraVolumeAfterPayment(c, uid, svc, arg)
	}
	if err == nil {
		return
	}
	b.Log.Printf("payment %s: %s paid by %s sits in the wallet, %s of %s did not happen: %v", rep.S("id_order"), rep.S("price"), uid, kind, svc, err)
	paid := php.NumberFormat(rep.F("price"), 0)
	if r := c.sendHTML(uid, sprintf(failed, paid), nil); !r.OK {
		b.Log.Printf("payment %s: could not tell chat %s that the money is in the wallet: %s", rep.S("id_order"), uid, r.Description)
	}
	msg := sprintf(adminFailed, escapeHTML(err.Error()), uid, escapeHTML(svc), paid, rep.S("id_order"))
	for _, a := range b.DB.AdminIDs() {
		if r := c.sendHTML(a, msg, nil); !r.OK {
			b.Log.Printf("payment %s: could not tell admin %s: %s", rep.S("id_order"), a, r.Description)
		}
	}
}

// renewAfterPayment renews svc for the buyer with the product code, and tells
// the buyer and the report channel as the wallet button would.
func (b *Bot) renewAfterPayment(c *Ctx, uid, buyerName, svc, code string) error {
	d := b.DB
	inv := ownedService(d, svc, uid)
	if inv == nil {
		return errServiceGone
	}
	panel := d.Select("marzban_panel", "*", "name_panel", inv.S("Service_location"))
	if panel == nil {
		return errPanelGone
	}
	p := renewalProduct(d, inv, code)
	if p == nil {
		return errProductGone
	}
	if err := b.renewService(uid, inv, panel, p); err != nil {
		return err
	}
	c.announceRenewal(uid, buyerName, inv, p)
	return nil
}

// extraVolumeAfterPayment adds gbS gigabytes to svc for the buyer, and tells
// the buyer and the report channel as the wallet button would.
func (b *Bot) extraVolumeAfterPayment(c *Ctx, uid, svc, gbS string) error {
	gb, ok := wholeGB(gbS)
	if !ok {
		return errBadVolume
	}
	d := b.DB
	inv := ownedService(d, svc, uid)
	if inv == nil {
		return errServiceGone
	}
	panel := d.Select("marzban_panel", "*", "name_panel", inv.S("Service_location"))
	if panel == nil {
		return errPanelGone
	}
	if err := b.addExtraVolume(uid, inv, panel, c.setting, gb); err != nil {
		return err
	}
	c.announceExtraVolume(uid, inv.S("username"), gbS, c.setting.F("Extra_volume")*gb)
	return nil
}

// TellDeliverFailed reports a payment whose money arrived but whose service
// or credit did not move, so it stays visible instead of being quietly marked
// paid while the admin is told it went through.
func (b *Bot) TellDeliverFailed(idUser, order string) {
	msg := "❌ <b>پول رسید ولی تحویل انجام نشد</b>\n\n" +
		"کاربر: <code>" + idUser + "</code>\n" +
		"کد پیگیری: <code>" + order + "</code>\n\n" +
		"این پرداخت همچنان در انتظار است؛ از «🧾 رسیدهای تایید نشده» دوباره تأییدش کن."
	for _, a := range b.DB.AdminIDs() {
		if r := b.TG.SendMessage(a, msg, nil, "HTML"); !r.OK {
			b.Log.Printf("deliver-failed notice for payment %s: could not reach chat %s: %s", order, a, r.Description)
		}
	}
	if b.DB.Select("user", "id", "id", idUser).Has() {
		b.TG.SendMessage(idUser, sprintf("users.moeny.deliver_failed", order), nil, "HTML")
	}
}

// systemCtx is a Ctx for work that does not come from a Telegram update.
func (b *Bot) systemCtx() *Ctx {
	c := b.newCtx(tg.Fields{})
	c.fromID = "0"
	c.setting = b.DB.Setting()
	c.adminIDs = b.DB.AdminIDs()
	c.user = db.Row{}
	c.loadTexts()
	return c
}
