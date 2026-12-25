package p2p

// RecvQueueBytesLimit reports the inbound byte cap the router resolved for an
// open channel, or 0 when the channel has none.
func (r *Router) RecvQueueBytesLimit(chID ChannelID) int64 {
	r.channelMtx.RLock()
	defer r.channelMtx.RUnlock()
	if b := r.channelRecvBudgets[chID]; b != nil {
		b.peerMtx.Lock()
		defer b.peerMtx.Unlock()
		return b.limit
	}
	return 0
}
