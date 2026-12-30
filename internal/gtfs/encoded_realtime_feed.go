package gtfs

import "sync"

// encodedRealtimeFeed shares one serialization among readers of an agency's
// export in a snapshot.
type encodedRealtimeFeed struct {
	once sync.Once
	body []byte
	err  error
}

func (feed *encodedRealtimeFeed) get(encode func() ([]byte, error)) ([]byte, error) {
	if feed == nil {
		return encode()
	}
	feed.once.Do(func() {
		feed.body, feed.err = encode()
	})
	return feed.body, feed.err
}
