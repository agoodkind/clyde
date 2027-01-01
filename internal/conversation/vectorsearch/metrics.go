package vectorsearch

func (c *Client) metricBackend() string {
	if _, ok := c.store.(*localBackend); ok {
		return "local"
	}

	return "milvus"
}
