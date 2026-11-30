package media

// The policies of the callers that share one rule across Go and Rust. Rust
// names them in its `zdx-go media` requests (cli), so each limit is defined
// once, here.

// TelegramPhoto is Telegram's sendPhoto: at most a 20:1 aspect ratio, a
// 1920 px long edge, and 10 MiB.
var TelegramPhoto = PhotoPolicy{
	Service:     "Telegram",
	MaxLongEdge: 1920,
	MaxAspect:   20,
	MaxBytes:    10 * 1024 * 1024,
	Qualities:   []int{85, 75, 65},
}

// PhotoPolicies are the photo policies a `photo` request may name.
var PhotoPolicies = map[string]PhotoPolicy{"telegram": TelegramPhoto}
