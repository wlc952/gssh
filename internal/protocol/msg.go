package protocol

const Revision = 11
const MsgReconnectSession uint16 = 31
const MsgPrune uint16 = 30
const MsgHello uint16 = 29
const Incompatible = -32008

// Message types: Client → Server (requests)
const (
	MsgConnect uint16 = 1 // Connect to SSH host
	MsgLocal   uint16 = 2 // Create local session
	// MsgDetach (3) and MsgAttach (5) removed — vacant, do not reuse
	MsgKill         uint16 = 4  // Kill session
	MsgList         uint16 = 8  // List sessions
	MsgUse          uint16 = 9  // Set default session
	MsgForward      uint16 = 10 // Start port forward
	MsgForwards     uint16 = 11 // List forwards
	MsgForwardClose uint16 = 12 // Close forward
	MsgSCP          uint16 = 13 // File transfer
	// MsgReconnect (17) removed — use MsgUse with credentials
	MsgPing     uint16 = 18 // Health check
	MsgStop     uint16 = 19 // Stop daemon
	MsgCancel   uint16 = 22 // Cancel a running task
	MsgTaskList uint16 = 23 // List tasks and history
	// Retired command and SFTP opcodes remain vacant. Never let an older
	// daemon silently execute a detached request as a synchronous command.
	MsgSubmit uint16 = 24
	MsgTask   uint16 = 25
	MsgLogs   uint16 = 26
	MsgWait   uint16 = 27
	MsgForget uint16 = 28
)

// Message types: Server → Client (responses)
const (
	MsgResult uint16 = 100 // Success result
	MsgError  uint16 = 101 // Error response
	MsgPong   uint16 = 102 // Ping response
	MsgPage   uint16 = 105 // Non-final page of a live stream
)
