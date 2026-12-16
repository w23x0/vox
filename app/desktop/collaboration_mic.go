package desktop

// 协作麦克风只提供本机来源。关闭撤销基于本次采集的授权，不影响按键听写。
func (c *Core) setCollaborationMic(enabled bool) error {
	key := captureKey{rate: 16000}
	if !enabled {
		return c.releaseAudio(key)
	}
	_, err := c.acquireAudio(key)
	return err
}

// MicrophoneOn 只认宿主设置的来源标记，其他声音和同名插件都不能冒充麦克风。
func (w Workspace) MicrophoneOn() bool {
	for _, s := range w.Streams {
		if s.Microphone && s.Provider == "" {
			return true
		}
	}
	return false
}
