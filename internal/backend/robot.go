package backend

import "context"

// RobotState maps to the JSON of GET /api/v1/robot/state (the backend's RobotState Pydantic model).
// Only the fields the agent uses are included. This payload is the backend's whitelist:
// motor_status.timestamp is not in it, so you cannot tell from here whether the driver died midway.
type RobotState struct {
	// Seconds (not milliseconds), whole-second precision, updated at 1 Hz. Only used to tell whether data has advanced.
	Timestamp int64  `json:"timestamp"`
	RobotID   string `json:"robot_id"`
	Map       string `json:"map"`
	// Which byobu session is running: MAINTENANCE / MANUAL / AUTO / UNKNOWN.
	// After the robot_state node starts, it is always AUTO until the first get_mode returns.
	Mode string `json:"mode"`
	// ERROR (a task failed; latched until a human releases it) > UNINITIALIZED (nobody has confirmed the position yet)
	// > RUNNING > CHARGING > WARNING (low battery) > IDLE. StateMessage is the reason.
	State        string `json:"state"`
	StateMessage string `json:"state_message"`
	LowLevelMode struct {
		// PPO / HIMLOCO / CHAMP / ISSAC / UNKNOWN
		Policy string `json:"policy"`
		// STAND / LOCOMOTION / LIE_DOWN / DAMPING / ESTOP / UNKNOWN.
		// It is also PPO/STAND when the driver does not report, so check whether MotorStatus is empty to tell.
		Motion string `json:"motion"`
	} `json:"low_level_mode"`
	// Only means the map -> base_link TF exists; it says nothing about localization quality.
	// When false, LocalizationStatus is an all-zero placeholder.
	LocalizationValid bool `json:"localization_valid"`
	// Whether localization has converged; judge quality by this, not LocalizationValid.
	LocalizationConverged bool `json:"localization_converged"`
	LocalizationStatus    struct {
		Position struct {
			X     float64 `json:"x"`
			Y     float64 `json:"y"`
			Theta float64 `json:"theta"` // degrees
		} `json:"position"`
		Velocity float64 `json:"velocity"`
	} `json:"localization_status"`
	NetworkStatus struct {
		RSSI int `json:"rssi"` // dBm; 0 means no wifi data received yet
	} `json:"network_status"`
	BatteryStatus struct {
		BatteryPercentage int `json:"battery_percentage"`
	} `json:"battery_status"`
	// An empty array means syncai_driver_manager is not publishing motor_states.
	MotorStatus []struct {
		Name        string `json:"name"`
		Temperature int    `json:"temperature"` // °C
		Error       int    `json:"error"`       // 0 means normal
	} `json:"motor_status"`
}

// GetRobotState reads the last robot state cached by the backend.
// Note: the backend keeps only the last one; after the node dies it still returns 200, with content frozen at the last one.
func (c *Client) GetRobotState(ctx context.Context) (RobotState, error) {
	var st RobotState
	err := c.getJSON(ctx, "/api/v1/robot/state", &st)
	return st, err
}
