package toolexec

import "context"

// DeliverSiblingFirstForTest deterministically drives handleWorkerResult for a
// parallel wave where the sibling canceled by waveCancel delivers its
// workerResult before the originally failing worker. The Gate must already have
// accepted ToolInvocation commits for both calls.
func DeliverSiblingFirstForTest(opCtx context.Context, b *Batch, failingIdx, canceledIdx int, primaryErr error) error {
	b.execOpCtx = opCtx
	b.waves = []waveSpec{{start: 0, end: len(b.calls)}}
	b.startWave()
	defer b.closeWave()
	b.calls[failingIdx].state = callInvoked
	b.calls[canceledIdx].state = callInvoked
	b.waveCancel(siblingExecuteError{err: primaryErr})
	if paused, err := b.handleWorkerResult(opCtx, workerResult{
		idx: canceledIdx, err: context.Canceled, ctxCanceled: true,
	}); paused || err != nil {
		return err
	}
	if paused, err := b.handleWorkerResult(opCtx, workerResult{
		idx: failingIdx, err: primaryErr, ctxCanceled: false,
	}); paused || err != nil {
		return err
	}
	return b.finalErr(opCtx)
}
