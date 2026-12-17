package net

func WithWindowsFirewall(manager Manager, configure func([]string) error) Manager {
	net := manager.(WindowsNetManager)
	net.configureFirewall = configure
	return net
}
