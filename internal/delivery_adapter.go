package internal

import (
	"context"
	"encoding/json"
)

type DeliveryAdapter interface {
	Deliver(ctx context.Context, ex *Execution, output json.RawMessage) error
	Name() string
}

var deliveryAdapters = make(map[string]DeliveryAdapter)

func RegisterDeliveryAdapter(name string, adapter DeliveryAdapter) {
	deliveryAdapters[name] = adapter
}

func GetDeliveryAdapter(name string) DeliveryAdapter {
	return deliveryAdapters[name]
}
