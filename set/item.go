package set

import "time"

// Interface for an item storeable in the set
type Item interface {
	Key() string
	Value() any
}

type item struct {
	key   string
	value any
}

func (item *item) Key() string {
	return item.key
}

func (item *item) Value() any {
	return item.value
}

func Itemize(key string, value any) Item {
	return &item{key, value}
}

type StringItem string

func (item StringItem) Key() string {
	return string(item)
}

func (item StringItem) Value() any {
	return true
}

func Expire(item Item, d time.Duration) Item {
	return &ExpiringItem{
		Item: item,
		Time: time.Now().Add(d),
	}
}

type ExpiringItem struct {
	Item
	time.Time
}

func (item *ExpiringItem) Expired() bool {
	return time.Now().After(item.Time)
}

func (item *ExpiringItem) Value() any {
	if item.Expired() {
		return nil
	}
	return item.Item.Value()
}
