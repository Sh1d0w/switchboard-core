package cli

// unitCommands are what Switchboard runs itself, the main processes of chats' units: their
// VMs and engines, Android devices and browsers.
var unitCommands = []Command{
	{"vm", "Machines", "", vmCmd},
	{"device", "Machines", "", deviceCmd},
	{"browser", "Machines", "", browserCmd},
}
