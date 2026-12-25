package domain

// BatchSubmitItem represents a single item in a batch submit request
type BatchSubmitItem struct {
	TaskID              string
	SubmitResultRequest SubmitResultRequest
}

// BatchSubmitResponse is the outcome of one item of a batch submit: the
// stored result, or the reason the item was refused.
type BatchSubmitResponse struct {
	TaskID string
	Result *ResultRecord
	Err    error
}
