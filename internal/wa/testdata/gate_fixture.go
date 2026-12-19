// Package fixture is the positive control of the AST gates in noreceipts_test.go:
// every forbidden selector appears here once, so the gates must flag this file.
// The go tool ignores testdata directories: this file is never built.
package fixture

func forbidden(cli, st, sqlstore, whatsmeow, securestore, types any) {
	cli.MarkRead()
	cli.SendPresence()
	cli.SendChatPresence()
	cli.SubscribePresence()
	cli.SetPassive()
	cli.SetForceActiveDeliveryReceipts()
	cli.SendAppState()
	_ = types.ReceiptTypeRead
	_ = types.ReceiptTypeReadSelf
	_ = types.ReceiptTypePlayed

	st.WhatsmeowContainer()
	sqlstore.NewWithDB()
	whatsmeow.NewClient()
	securestore.WrapContainer()
	_ = sqlstore.LIDMap
}
