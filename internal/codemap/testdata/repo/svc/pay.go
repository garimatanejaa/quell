package svc

func charge(order int) {
	slog.Error("payment failed for order", "order", order)
	log.Printf("payment timeout for order %d after %dms", order, 30000)
}
