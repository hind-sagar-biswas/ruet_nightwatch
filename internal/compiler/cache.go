package compiler

import "sync"

// ruleCache is a thread-safe in-memory cache keyed by exact rule.Text.
type ruleCache struct {
	mu    sync.RWMutex
	items map[string]compiledBody
}

func newRuleCache() *ruleCache {
	return &ruleCache{
		items: make(map[string]compiledBody),
	}
}

func (c *ruleCache) get(text string) (compiledBody, bool) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	b, ok := c.items[text]
	if !ok {
		return compiledBody{}, false
	}
	return compiledBody{
		When: b.When.clone(),
		Then: b.Then,
		Stop: b.Stop,
	}, true
}

func (c *ruleCache) set(text string, body compiledBody) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.items[text] = compiledBody{
		When: body.When.clone(),
		Then: body.Then,
		Stop: body.Stop,
	}
}
