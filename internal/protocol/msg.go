package protocol

const Revision = 12
const Incompatible = -32008

// Message types: Client → Server (requests)
const (
	MsgConnect uint16 = 1 // Connect to SSH host
	// Local sessions (2), detach (3), attach (5) and use (9) are retired.
	MsgKill         uint16 = 4  // Kill session
	MsgList         uint16 = 8  // List sessions
	MsgForward      uint16 = 10 // Start port forward
	MsgForwards     uint16 = 11 // List forwards
	MsgForwardClose uint16 = 12 // Close forward
	MsgSCP          uint16 = 13 // File transfer
	MsgPing         uint16 = 18 // Health check
	MsgStop         uint16 = 19 // Stop daemon
	MsgCancel       uint16 = 22 // Cancel a running task
	MsgTaskList     uint16 = 23 // List tasks and history
	// Retired command and SFTP opcodes remain vacant. Never let an older
	// daemon silently execute a detached request as a synchronous command.
	MsgSubmit           uint16 = 24
	MsgTask             uint16 = 25
	MsgLogs             uint16 = 26
	MsgWait             uint16 = 27
	MsgForget           uint16 = 28
	MsgHello            uint16 = 29
	MsgPrune            uint16 = 30
	MsgReconnectSession uint16 = 31
)

// Message types: Server → Client (responses)
const (
	MsgResult uint16 = 100 // Success result
	MsgError  uint16 = 101 // Error response
	MsgPong   uint16 = 102 // Ping response
	MsgPage   uint16 = 105 // Non-final page of a live stream
)
