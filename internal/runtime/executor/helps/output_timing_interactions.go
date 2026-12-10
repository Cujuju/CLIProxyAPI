package helps

import "github.com/MoeForge/moego/ojson"

func classifyInteractionsOutputFrame(root ojson.Result) outputFrame {
	frame := outputFrame{terminalError: root.Get("error").IsObject()}
	_, frame.usage = ParseInteractionsStreamUsage([]byte(root.Raw))
	switch root.Get("event_type").String() {
	case "step.delta":
		delta := root.Get("delta")
		switch delta.Get("type").String() {
		case "text":
			frame.output = hasOutputText(delta, "text", "content.text")
		case "arguments_delta":
			frame.output = hasOutputText(delta, "arguments")
		case "thought_summary":
			frame.summaryReasoning = hasOutputText(delta, "text", "content.text")
			frame.output = frame.summaryReasoning
		case "thought_signature":
			frame.opaqueReasoning = hasOutputText(delta, "signature", "thought_signature", "thoughtSignature")
		}
	case "interaction.completed", "finish":
		status := root.Get("interaction.status").String()
		if status == "" {
			status = root.Get("status").String()
		}
		switch status {
		case "failed", "cancelled", "incomplete":
			frame.terminalError = true
		}
		frame.terminal = !frame.terminalError
	case "interaction.failed", "response.failed", "error":
		frame.terminalError = true
	}
	return frame
}
