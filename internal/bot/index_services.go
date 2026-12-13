package bot

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"

	"github.com/Liwyd/mit-seller/internal/db"
	"github.com/Liwyd/mit-seller/internal/panels"
	"github.com/Liwyd/mit-seller/internal/php"
	"github.com/Liwyd/mit-seller/internal/tg"
)

// secServices covers "Purchased services" through the cancel-service request.
func (c *Ctx) secServices() bool {
	d := c.db()
	if c.text == c.texts["text_Purchased_services"] || c.datain == "backorder" || c.text == "/services" {
		n := d.Count("SELECT COUNT(*) FROM invoice WHERE id_user = ? AND "+activeInvoiceWhere, c.fromID)
		if n == 0 && c.setting.S("NotUser") == "0" {
			c.send(c.fromID, T("users.sell.service_not_available"), nil, "html")
			return true
		}
		c.setUser("pagenumber", "1")
		k := c.serviceListKeyboard(1, "🌟")
		if c.datain == "backorder" {
			c.edit(T("users.sell.service_sell"), k)
		} else {
			c.send(c.fromID, T("users.sell.service_sell"), k, "html")
		}
	}
	if c.datain == "next_page" {
		total := d.SelectCount("invoice", "id_user", c.fromID)
		page := c.user.I("pagenumber")
		next := page + 1
		if page*10 > total {
			next = 1
		}
		k := c.serviceListKeyboard(next, "🌟️")
		c.setUser("pagenumber", next)
		c.edit(c.textCallback, k)
	} else if c.datain == "previous_page" {
		page := c.user.I("pagenumber")
		next := page - 1
		if page <= 1 {
			next = 1
		}
		k := c.serviceListKeyboard(next, "🌟️")
		c.setUser("pagenumber", next)
		c.edit(c.textCallback, k)
	}
	if c.datain == "usernotlist" {
		c.send(c.fromID, T("users.status.SendUsername"), c.kbBackUser(), "html")
		c.step("getusernameinfo")
	}
	if c.stepIs("getusernameinfo") {
		if !wordName(c.text) {
			c.send(c.fromID, T("users.status.Invalidusername"), c.kbBackUser(), "html")
			return true
		}
		c.setUser("Processing_value", c.text)
		c.send(c.fromID, T("users.Service.Location"), c.kbPanelsUser(), "html")
		c.step("getdata")
	} else if c.m(`locationnotuser_(.*)`) {
		panel := d.Select("marzban_panel", "name_panel", "id", c.g(1))
		typed := c.user.S("Processing_value")
		return c.secClaim(panel.S("name_panel"), typed, c.b.PM.DataUser(panel.S("name_panel"), typed))
	}
	if c.m(`product_(\w+)`) {
		if c.serviceCard(c.g(1)) {
			return true
		}
	}
	return c.serviceActions()
}

// lastOnline formats online_at the way the PHP card did.
func lastOnline(v string, isNull bool) string {
	switch v {
	case "online":
		return T("users.online")
	case "offline":
		return T("users.offline")
	}
	if isNull || v == "" {
		return T("users.status.notconnected")
	}
	ts, ok := php.Strtotime(v)
	if !ok {
		ts = 0
	}
	return php.Jdate("Y/m/d h:i:s", ts)
}

func (c *Ctx) serviceCard(username string) bool {
	d := c.db()
	c.username = username
	inv := d.Select("invoice", "*", "username", username)
	panel := d.Select("marzban_panel", "*", "name_panel", inv.S("Service_location"))
	out := c.b.PM.DataUser(inv.S("Service_location"), username)
	if out.Isset("msg") && out.S("msg") == "User not found" {
		c.send(c.fromID, T("users.status.usernotfound"), c.kbMain(), "html")
		d.Update("invoice", "Status", "disabledn", "id_invoice", inv.S("id_invoice"))
		return true
	}
	if out.S("status") == "Unsuccessful" {
		c.send(c.fromID, T("users.status.error"), c.kbMain(), "html")
		return true
	}
	online := lastOnline(out.S("online_at"), !out.Isset("online_at"))
	s := describe(out, true)
	var k *tg.InlineKeyboard
	var info string
	if s.status != "active" && s.status != "on_hold" {
		k = ik(
			row(cb(T("users.extend.title"), "extend_"+username)),
			row(cb(T("users.status.RemoveSerivecbtn"), "removebyuser-"+username), cb(T("users.Extra_volume.sellextra"), "Extra_volume_"+username)),
			row(cb(T("users.status.backlist"), "backorder")),
		)
		info = sprintf("users.status.InfoSerivceDisable", s.statusVar, out.S("username"), inv.S("Service_location"), inv.S("id_invoice"), s.lastTraffic, s.used, s.expiration, s.day)
	} else {
		type item struct{ key, text, data string }
		items := []item{
			{"linksub", T("users.status.linksub"), "subscriptionurl_"},
			{"config", T("users.status.config"), "config_"},
			{"extend", T("users.extend.title"), "extend_"},
			{"changelink", T("users.changelink.btntitle"), "changelink_"},
			{"removeservice", T("users.removeconfig.btnremoveuser"), "removeserviceuserco-"},
			{"Extra_volume", T("users.Extra_volume.sellextra"), "Extra_volume_"},
		}
		drop := map[string]bool{}
		switch panel.S("type") {
		case "wgdashboard":
			drop["config"], drop["changelink"] = true, true
		case "mikrotik":
			for _, x := range []string{"Extra_volume", "linksub", "config", "extend", "changelink"} {
				drop[x] = true
			}
		}
		if inv.S("name_product") == "usertest" {
			drop["removeservice"] = true
		}
		var rows [][]B
		var tmp []B
		for _, it := range items {
			if drop[it.key] {
				continue
			}
			tmp = append(tmp, cb(it.text, it.data+username))
			if len(tmp) == 2 {
				rows = append(rows, tmp)
				tmp = nil
			}
		}
		if len(tmp) > 0 {
			rows = append(rows, tmp)
		}
		rows = append(rows, row(cb(T("users.status.backlist"), "backorder")))
		k = ik(rows...)
		if panel.S("type") == "mikrotik" {
			info = sprintf("users.status.InfoSerivceActive_mikrotik", s.statusVar, out.S("username"), out.S("subscription_url"), inv.S("Service_location"), inv.S("id_invoice"), s.lastTraffic, s.used, s.expiration, s.day)
		} else {
			info = sprintf("users.status.InfoSerivceActive", s.statusVar, out.S("username"), inv.S("Service_location"), inv.S("id_invoice"), online, s.lastTraffic, s.used, s.expiration, s.day)
		}
	}
	c.edit(info, k)
	return false
}

// sendQR sends a QR code photo (falls back to a text message if the code
// cannot be drawn, e.g. empty content).
func (c *Ctx) sendQR(chat any, content, caption string, markup tg.Markup) {
	png, err := qrPNG(content)
	if err != nil {
		c.sendHTML(chat, caption, markup)
		return
	}
	c.b.TG.SendPhotoFile(chat, png, caption, markup)
}

// productModifyConfig is the per-panel "set expiry and volume" payload used
// when a service is renewed. ok=false for panels handled separately.
func renewConfig(panelType, inboundID string, product db.Row) (map[string]any, bool) {
	days := product.S("Service_time")
	var newDate int64
	if php.Intval(days) != 0 {
		newDate = php.PlusDaysUnix(days)
	}
	dataLimit := float64(php.Intval(product.S("Volume_constraint"))) * math.Pow(1024, 3)
	switch panelType {
	case "marzban", "mit", "nexra":
		return map[string]any{"expire": newDate, "data_limit": int64(dataLimit)}, true
	case "marzneshin":
		return map[string]any{"expire_date": newDate, "data_limit": int64(dataLimit)}, true
	case "x-ui_single", "alireza":
		ms := php.PlusDaysUnix(days) * 1000
		settings, _ := json.Marshal(map[string]any{"clients": []any{map[string]any{"totalGB": int64(dataLimit), "expiryTime": ms, "enable": true}}})
		cfg := map[string]any{"settings": string(settings)}
		if panelType == "alireza" {
			cfg["id"] = php.Intval(inboundID)
		}
		return cfg, true
	case "s_ui":
		return map[string]any{"volume": int64(dataLimit), "expiry": php.PlusDaysUnix(days), "enable": true}, true
	}
	return nil, false
}

func (c *Ctx) serviceActions() bool {
	d := c.db()
	pm := c.b.PM
	switch {
	case c.m(`subscriptionurl_(\w+)`):
		username := c.g(1)
		c.username = username
		inv := d.Select("invoice", "*", "username", username)
		panel := d.Select("marzban_panel", "*", "name_panel", inv.S("Service_location"))
		out := pm.DataUser(inv.S("Service_location"), username)
		sub := out.S("subscription_url")
		caption := "<code>" + sub + "</code>"
		if panel.S("type") == "wgdashboard" {
			caption = ""
		}
		c.sendQR(c.fromID, sub, caption, nil)
		if panel.S("type") == "wgdashboard" {
			c.b.TG.SendDocument(c.fromID, panel.S("inboundid")+"_"+inv.S("id_invoice")+".conf", []byte(sub), T("users.buy.configwg"))
		}
	case c.m(`config_(\w+)`):
		username := c.g(1)
		c.username = username
		inv := d.Select("invoice", "*", "username", username)
		out := pm.DataUser(inv.S("Service_location"), username)
		for _, cfg := range out.List("links") {
			c.sendQR(c.fromID, cfg, "<code>"+cfg+"</code>", nil)
		}
	case c.m(`extend_(\w+)`):
		username := c.g(1)
		c.username = username
		inv := d.Select("invoice", "*", "username", username)
		out := pm.DataUser(inv.S("Service_location"), username)
		if out.S("status") == "Unsuccessful" {
			c.send(c.fromID, T("users.status.error"), nil, "html")
			return true
		}
		if out.S("status") == "on_hold" {
			c.send(c.fromID, T("users.status.error_onhold"), nil, "html")
			return true
		}
		c.setUser("Processing_value", username)
		var rows [][]B
		for _, p := range d.MustQuery("SELECT name_product, code_product FROM product WHERE (Location = ? OR location = '/all')", inv.S("Service_location")) {
			rows = append(rows, row(cb(p.S("name_product"), "serviceextendselect_"+p.S("code_product"))))
		}
		rows = append(rows, row(cb(T("users.backorder"), "product_"+username)))
		c.edit(T("users.extend.selectservice"), ik(rows...))
	case c.m(`serviceextendselect_(\w+)`):
		code := c.g(1)
		pv := c.user.S("Processing_value")
		inv := d.Select("invoice", "*", "username", pv)
		if inv == nil {
			c.sendHTML(c.fromID, T("users.extend.error2"), nil)
			return true
		}
		p := d.One("SELECT * FROM product WHERE (Location = ? OR location = '/all') AND code_product = ? LIMIT 1", inv.S("Service_location"), code)
		if p == nil {
			c.sendHTML(c.fromID, T("users.extend.error2"), nil)
			return true
		}
		d.Update("invoice", "name_product", p.S("name_product"), "username", pv)
		d.Update("invoice", "Service_time", p.S("Service_time"), "username", pv)
		d.Update("invoice", "Volume", p.S("Volume_constraint"), "username", pv)
		d.Update("invoice", "price_product", p.S("price_product"), "username", pv)
		c.setUser("Processing_value_one", code)
		k := ik(row(cb(T("users.extend.confirm"), "confirmserivce-"+code)), row(cb(T("users.backhome"), "backuser")))
		c.edit(sprintf("users.extend.invoicExtend", inv.S("username"), p.S("name_product"), p.S("price_product"), p.S("Service_time"), p.S("Service_time"), p.S("Volume_constraint")), k)
	case c.m(`confirmserivce-(.*)`):
		return c.confirmRenew(c.g(1))
	case c.m(`changelink_(\w+)`):
		username := c.g(1)
		c.username = username
		k := ik(row(cb(T("users.changelink.confirm"), "confirmchange_"+username)), row(cb(T("users.status.backservice"), "product_"+username)))
		c.edit(T("users.changelink.warnchange"), k)
	case c.m(`confirmchange_(\w+)`):
		username := c.g(1)
		inv := d.Select("invoice", "*", "username", username)
		panel := d.Select("marzban_panel", "*", "name_panel", inv.S("Service_location"))
		pm.RevokeSub(panel.S("name_panel"), username)
		c.edit(T("users.changelink.confirmed"), ik(row(cb(T("users.status.backservice"), "product_"+username))))
	case c.m(`Extra_volume_(\w+)`):
		username := c.g(1)
		c.username = username
		c.setUser("Processing_value", username)
		c.sendHTML(c.fromID, sprintf("users.Extra_volume.VolumeValue", c.setting.S("Extra_volume")), c.kbBackUser())
		c.step("getvolumeextra")
	case c.stepIs("getvolumeextra"):
		if !php.CtypeDigit(c.text) {
			c.sendHTML(c.fromID, T("Admin.Product.Invalidvolume"), c.kbBackUser())
			return true
		}
		if php.Floatval(c.text) < 1 {
			c.sendHTML(c.fromID, T("users.Extra_volume.invalidprice"), c.kbBackUser())
			return true
		}
		k := ik(row(cb(T("users.Extra_volume.extracheck"), "confirmaextra_"+c.text)))
		price := nf(php.Floatval(c.text) * c.setting.F("Extra_volume"))
		c.sendHTML(c.fromID, sprintf("users.Extra_volume.invoiceExtraVolume", nf(c.setting.F("Extra_volume")), price, c.text), k)
		c.step("home")
	case c.m(`confirmaextra_(\w+)`):
		return c.confirmExtraVolume(c.g(1))
	case c.m(`removeserviceuserco-(\w+)`):
		username := c.g(1)
		c.username = username
		inv := d.Select("invoice", "*", "username", username)
		panel := d.Select("marzban_panel", "*", "name_panel", inv.S("Service_location"))
		out := pm.DataUser(panel.S("name_panel"), username)
		if out.Isset("status") {
			switch out.S("status") {
			case "expired", "limited", "disabled":
				c.send(c.fromID, T("users.status.notusername"), nil, "html")
				return true
			}
		}
		if d.SelectCount("cancel_service", "username", username) != 0 {
			c.send(c.fromID, T("users.status.errorexits"), nil, "html")
			return true
		}
		c.edit(T("users.status.descriptions_removeservice"), ik(row(cb(T("users.status.RequestRemove"), "confirmremoveservices-"+username))))
	case c.m(`removebyuser-(\w+)`):
		username := c.g(1)
		c.username = username
		inv := d.Select("invoice", "*", "username", username)
		pm.RemoveUser(inv.S("Service_location"), inv.S("username"))
		d.Update("invoice", "status", "removebyuser", "id_invoice", inv.S("id_invoice"))
		c.report(sprintf("Admin.Report.NotifRemoveByUser", inv.S("username")))
		c.del()
		c.send(c.fromID, T("users.status.RemovedService"), nil, "html")
	case c.m(`confirmremoveservices-(\w+)`):
		if d.Count("SELECT COUNT(*) FROM cancel_service WHERE id_user = ? AND status = 'waiting'", c.fromID) != 0 {
			c.sendHTML(c.fromID, T("users.status.exitsrequsts"), nil)
			return true
		}
		svc := c.g(1)
		inv := d.Select("invoice", "*", "username", svc)
		panel := d.Select("marzban_panel", "*", "name_panel", inv.S("Service_location"))
		d.Exec("INSERT IGNORE INTO cancel_service (id_user, username,description,status) VALUES (?, ?, ?, ?)", c.fromID, svc, "0", "waiting")
		out := pm.DataUser(panel.S("name_panel"), svc)
		s := describe(out, false)
		msg := sprintf("users.status.RequestInfoRemove", c.fromID, c.username, inv.S("username"), s.statusVar, inv.S("Service_location"), inv.S("id_invoice"), s.used, s.lastTraffic, s.remaining, s.expiration, s.day)
		k := ik(row(cb(T("users.removeconfig.btnremoveuser"), "remoceserviceadmin-"+svc), cb(T("users.removeconfig.rejectremove"), "rejectremoceserviceadmin-"+svc)))
		for _, a := range c.adminIDs {
			c.send(a, msg, k, "html")
			c.stepOf(a, "home")
		}
		c.del()
		c.send(c.fromID, T("users.removeconfig.accepetrequest"), c.kbMain(), "html")
	}
	return false
}

// Why a renewal or an extra-volume purchase did not happen. All of them leave
// the buyer's money where it was: errWalletShort means nothing was taken, and a
// panelRefusal means what was taken has been given back.
var (
	errWalletShort = errors.New("موجودی کیف پول برای قیمت فعلی کافی نیست")
	errServiceGone = errors.New("سرویس مشتری پیدا نشد")
	errPanelGone   = errors.New("پنل سرویس پیدا نشد")
	errProductGone = errors.New("محصول تمدید پیدا نشد")
	errBadVolume   = errors.New("حجم درخواستی معتبر نیست")
)

// panelRefusal is the panel saying no after the price was taken. detail is
// what it said, and says so when the price could not be given back either.
type panelRefusal struct{ detail string }

func (e *panelRefusal) Error() string { return e.detail }

// debitWallet takes amount from a customer's balance in one statement that only
// succeeds while the balance covers it, so two purchases running together
// cannot both spend the same money. errWalletShort means nothing was taken.
func (b *Bot) debitWallet(uid string, amount float64) error {
	if amount <= 0 {
		return nil
	}
	res, err := b.DB.Exec("UPDATE user SET Balance = Balance - ? WHERE id = ? AND Balance >= ?", amount, uid, amount)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return errWalletShort
	}
	return nil
}

// refundWallet gives back what debitWallet took. It adds to whatever the
// balance is now rather than writing back a balance read earlier, which would
// undo a top-up that arrived in between.
func (b *Bot) refundWallet(uid string, amount float64) error {
	if amount <= 0 {
		return nil
	}
	_, err := b.DB.Exec("UPDATE user SET Balance = Balance + ? WHERE id = ?", amount, uid)
	if err != nil {
		b.Log.Printf("could not give %s back to the wallet of %s: %v", php.NumStr(amount), uid, err)
	}
	return err
}

// refused builds the error for a panel that said no, after the price was
// given back (or failed to be).
func (b *Bot) refused(uid string, amount float64, detail string) error {
	if err := b.refundWallet(uid, amount); err != nil {
		detail += "\n⚠️ بازگرداندن " + php.NumStr(amount) + " تومان به کیف پول ناموفق بود، دستی بررسی کنید: " + err.Error()
	}
	return &panelRefusal{detail: detail}
}

// confirmRenew is the customer pressing "confirm" on a renewal. The wallet pays
// for it when it can; when it cannot the customer is sent to pay the difference,
// and DirectPayment finishes the renewal when that payment is approved.
func (c *Ctx) confirmRenew(code string) bool {
	d := c.db()
	c.del()
	pv := c.user.S("Processing_value")
	inv := d.Select("invoice", "*", "username", pv)
	if inv == nil {
		c.sendHTML(c.fromID, T("users.extend.error2"), nil)
		return true
	}
	panel := d.Select("marzban_panel", "*", "name_panel", inv.S("Service_location"))
	if panel == nil {
		c.sendHTML(c.fromID, T("users.extend.error2"), nil)
		return true
	}
	p := renewalProduct(d, inv, code)
	if p == nil {
		c.sendHTML(c.fromID, T("users.extend.error2"), nil)
		return true
	}
	balance := c.user.F("Balance")
	price := p.F("price_product")
	if balance < price {
		return c.renewNeedsPayment(inv, code, price-balance)
	}
	svc := inv.S("username")
	if err := c.b.renewService(c.fromID, inv, panel, p); err != nil {
		if errors.Is(err, errWalletShort) {
			// the balance fell between reading it and taking the price
			return c.renewNeedsPayment(inv, code, c.shortBy(price))
		}
		c.sendHTML(c.fromID, T("users.extend.ErrorExtend"), c.kbMain())
		for _, a := range c.adminIDs {
			c.sendHTML(a, sprintf("Admin.Report.ErrorExtend", err.Error(), c.fromID, svc), nil)
		}
		return true
	}
	c.announceRenewal(c.fromID, c.username, inv, p)
	return false
}

// shortBy is how much the wallet is short of price right now. It is read again
// after an atomic debit found the balance too low, because the balance in c.user
// is the one from the start of the update; should a top-up have landed since,
// the whole price is asked for rather than a negative amount.
func (c *Ctx) shortBy(price float64) float64 {
	if m := price - c.db().Select("user", "Balance", "id", c.fromID).F("Balance"); m > 0 {
		return m
	}
	return price
}

// renewNeedsPayment sends the customer to pay what the wallet is short of for
// a renewal. Processing_value_one holds the product code until here, and
// Processing_value the service name until the next line overwrites it with the
// amount, so what is being paid for is written down first: the payment is
// tagged from it, and DirectPayment renews the service when it is approved.
func (c *Ctx) renewNeedsPayment(inv db.Row, code string, missing float64) bool {
	c.setUser("Processing_value_tow", stateRenew)
	c.setUser("Processing_value_one", inv.S("username")+"|"+code)
	c.setUser("Processing_value", php.NumStr(missing))
	c.sendHTML(c.fromID, T("users.sell.None-credit"), c.kbStepPayment())
	c.sendHTML(c.fromID, T("users.sell.selectpayment"), c.kbBackUser())
	c.step("get_step_payment")
	return true
}

// renewService takes the product's price from the buyer's wallet and renews the
// service on its panel. It needs no Telegram update, so it serves the wallet
// button and an approved payment alike, and it says nothing to anyone: the
// caller reports the outcome.
//
// On any error the buyer's balance is what it was before the call.
func (b *Bot) renewService(buyerID string, inv, panel, p db.Row) error {
	pm := b.PM
	price := p.F("price_product")
	if err := b.debitWallet(buyerID, price); err != nil {
		return err
	}
	svc, location, typ := inv.S("username"), inv.S("Service_location"), panel.S("type")
	pm.ResetUserDataUsage(location, svc)
	if cfg, ok := renewConfig(typ, panel.S("inboundid"), p); ok {
		res := pm.Modifyuser(svc, location, cfg)
		if panels.IsMitType(typ) && res.Isset("detail") {
			// The Mit panel refused (usually: the reseller is out of traffic). The
			// PHP bot kept the money anyway; give it back.
			return b.refused(buyerID, price, res.S("detail"))
		}
	} else if typ == "wgdashboard" {
		b.renewWG(svc, location, p)
	}
	b.DB.Update("invoice", "Status", "active", "id_invoice", inv.S("id_invoice"))
	return nil
}

// announceRenewal tells the buyer the renewal is done and the report channel
// about it. buyerName is the buyer's Telegram username.
func (c *Ctx) announceRenewal(buyerID, buyerName string, inv, p db.Row) {
	svc := inv.S("username")
	k := ik(row(cb(T("users.status.backlist"), "backorder")), row(cb(T("users.status.backservice"), "product_"+svc)))
	balanceNow := nfs(c.db().Select("user", "Balance", "id", buyerID).S("Balance"))
	c.sendHTML(buyerID, T("users.extend.thanks"), k)
	c.report(sprintf("Admin.Report.extend", buyerID, buyerName, p.S("name_product"), nfs(p.S("price_product")), svc, balanceNow, inv.S("Service_location")))
}

func jobIndex(jobs []any, field string) int {
	for i, j := range jobs {
		if m, ok := j.(map[string]any); ok && m["Field"] == field {
			return i
		}
	}
	return len(jobs)
}

func (b *Bot) renewWG(svc, location string, p db.Row) {
	pm := b.PM
	pm.WGAllowAccess(location, svc)
	u := pm.WGGetUser(svc, location)
	jobs, _ := u["jobs"].([]any)
	if i := jobIndex(jobs, "date"); i < len(jobs) {
		pm.WGDeleteJob(location, map[string]any{"Job": jobs[i]})
	} else {
		pm.WGDeleteJob(location, map[string]any{"Job": nil})
	}
	if i := jobIndex(jobs, "total_data"); i < len(jobs) {
		pm.WGDeleteJob(location, map[string]any{"Job": jobs[i]})
	} else {
		pm.WGDeleteJob(location, map[string]any{"Job": nil})
	}
	id, _ := u["id"].(string)
	if php.Intval(p.S("Service_time")) != 0 {
		pm.WGSetJob(location, "date", php.Date("Y-m-d H:i:s", php.PlusDaysUnix(p.S("Service_time"))), id)
	}
	pm.WGSetJob(location, "total_data", p.S("Volume_constraint"), id)
}

// confirmExtraVolume is the customer pressing "confirm" on an extra-volume
// purchase; like confirmRenew it sends them to pay the difference when the
// wallet is short.
func (c *Ctx) confirmExtraVolume(volumeS string) bool {
	d := c.db()
	volume := php.Floatval(volumeS)
	priceExtra := c.setting.F("Extra_volume") * volume
	c.edit(c.textCallback, ik())
	pv := c.user.S("Processing_value")
	inv := d.Select("invoice", "*", "username", pv)
	if inv == nil {
		c.send(c.fromID, T("users.status.error"), nil, "html")
		return true
	}
	panel := d.Select("marzban_panel", "*", "name_panel", inv.S("Service_location"))
	if panel == nil {
		c.send(c.fromID, T("users.status.error"), nil, "html")
		return true
	}
	balance := c.user.F("Balance")
	priced := php.Intval(c.setting.S("Extra_volume")) != 0
	if balance < priceExtra && priced {
		return c.extraNeedsPayment(inv, volume, priceExtra-balance)
	}
	if err := c.b.addExtraVolume(c.fromID, inv, panel, c.setting, volume); err != nil {
		if errors.Is(err, errWalletShort) {
			// the balance fell between reading it and taking the price
			return c.extraNeedsPayment(inv, volume, c.shortBy(priceExtra))
		}
		c.sendHTML(c.fromID, T("users.Extra_volume.ErrorExtra"), c.kbMain())
		for _, a := range c.adminIDs {
			c.sendHTML(a, sprintf("Admin.Report.ErrorExtraVolume", err.Error(), c.fromID, inv.S("username")), nil)
		}
		return true
	}
	c.announceExtraVolume(c.fromID, inv.S("username"), volumeS, priceExtra)
	return false
}

// extraNeedsPayment is renewNeedsPayment for extra volume: the service and the
// GB are written down before Processing_value becomes the amount to pay.
func (c *Ctx) extraNeedsPayment(inv db.Row, volume, missing float64) bool {
	c.setUser("Processing_value_tow", stateExtraVolume)
	c.setUser("Processing_value_one", inv.S("username")+"|"+php.NumStr(volume))
	c.setUser("Processing_value", php.NumStr(missing))
	c.sendHTML(c.fromID, T("users.sell.None-credit"), c.kbStepPayment())
	c.step("get_step_payment")
	return true
}

// addExtraVolume takes the price of gb gigabytes (at setting's Extra_volume
// rate) from the buyer's wallet and adds them to the service on its panel. Like
// renewService it needs no Telegram update and says nothing to anyone, and on
// any error the buyer's balance is what it was before the call.
func (b *Bot) addExtraVolume(buyerID string, inv, panel, setting db.Row, gb float64) error {
	pm := b.PM
	extra := setting.F("Extra_volume")
	price := extra * gb
	priced := php.Intval(setting.S("Extra_volume")) != 0
	svc, location := inv.S("username"), inv.S("Service_location")
	// Read the service before taking any money: the new limit is the current
	// one plus the extra, so a failed read (data_limit 0) would cut the
	// customer's volume down to just the extra, and an unlimited service
	// (data_limit 0 too) would become a capped one.
	out := pm.DataUser(panel.S("name_panel"), svc)
	if out.S("status") == "Unsuccessful" {
		return fmt.Errorf("the panel could not read the service: %v", out["msg"])
	}
	if panel.S("type") != "wgdashboard" && out.F("data_limit") <= 0 {
		return errors.New("the service has unlimited volume; extra volume would cap it")
	}
	if priced {
		if err := b.debitWallet(buyerID, price); err != nil {
			return err
		}
	}
	gib := math.Pow(1024, 3)
	dataLimit := out.F("data_limit") + gb*gib
	var cfg map[string]any
	switch panel.S("type") {
	case "marzban", "mit", "nexra", "marzneshin":
		cfg = map[string]any{"data_limit": jsonNum(dataLimit)}
	case "x-ui_single", "alireza":
		s, _ := json.Marshal(map[string]any{"clients": []any{map[string]any{"totalGB": jsonNum(dataLimit)}}})
		cfg = map[string]any{"settings": string(s)}
		if panel.S("type") == "alireza" {
			cfg["id"] = php.Intval(panel.S("inboundid"))
		}
	case "s_ui":
		cfg = map[string]any{"volume": jsonNum(dataLimit)}
	case "wgdashboard":
		total := out.F("data_limit") / gib
		if extra != 0 {
			total += gb / extra
		} else {
			total += gb // PHP divided by zero here and crashed
		}
		u := pm.WGGetUser(svc, location)
		jobs, _ := u["jobs"].([]any)
		i := jobIndex(jobs, "total_data")
		pm.WGAllowAccess(location, svc)
		id, _ := u["id"].(string)
		if i < len(jobs) {
			pm.WGDeleteJob(location, map[string]any{"Job": jobs[i]})
		} else {
			pm.WGResetData(id, location)
		}
		pm.WGSetJob(location, "total_data", php.FloatToString(total), id)
	}
	res := pm.Modifyuser(svc, panel.S("name_panel"), cfg)
	if panels.IsMitType(panel.S("type")) && res.Isset("detail") {
		if priced {
			return b.refused(buyerID, price, res.S("detail"))
		}
		return &panelRefusal{detail: res.S("detail")}
	}
	return nil
}

// announceExtraVolume tells the buyer the volume was added and the report
// channel about it. volumeS is the GB as the customer typed them.
func (c *Ctx) announceExtraVolume(buyerID, svc, volumeS string, price float64) {
	c.sendHTML(buyerID, T("users.Extra_volume.extraadded"), ik(row(cb(T("users.status.backservice"), "product_"+svc))))
	c.report(sprintf("Admin.Report.Extra_volume", buyerID, volumeS, nf(price)))
}

// jsonNum keeps whole numbers integral in JSON like PHP's json_encode.
func jsonNum(f float64) any {
	if f == math.Trunc(f) && math.Abs(f) < 9e18 {
		return int64(f)
	}
	return f
}
