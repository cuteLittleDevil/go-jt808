package adapter

import (
	"fmt"

	"github.com/cuteLittleDevil/go-jt808/protocol"
	"github.com/cuteLittleDevil/go-jt808/protocol/jt808"
)

type packageParse struct {
	frameReader *jt808.FrameReader
}

func newPackageParse() *packageParse {
	return &packageParse{
		frameReader: jt808.NewFrameReader(),
	}
}

func (p *packageParse) clear() {
	p.frameReader.Clear()
}

func (p *packageParse) unpack(data []byte) (msgs []*message, err error) {
	if len(data) == 0 {
		return nil, nil
	}
	prevPending := p.frameReader.Pending()
	if prevPending == 0 {
		if data[0] != jt808.FrameSign {
			return nil, fmt.Errorf("%w [%x]", protocol.ErrUnqualifiedData, data)
		}
		if frame, ok := p.frameReader.FeedSingleComplete(data); ok {
			return p.decodeFrame(frame, msgs)
		}
	}
	p.frameReader.Append(data)
	consumed := 0
	for {
		frame, ok := p.frameReader.PopFrame()
		if !ok {
			break
		}
		consumed += len(frame)
		msgs, err = p.decodeFrame(frame, msgs)
		if err != nil {
			return msgs, err
		}
	}
	if p.frameReader.Pending() > 0 && consumed > prevPending {
		rem := data[consumed-prevPending:]
		if rem[0] != jt808.FrameSign {
			return msgs, fmt.Errorf("%w [%x]", protocol.ErrUnqualifiedData, rem)
		}
	}
	return msgs, nil
}

func (p *packageParse) decodeFrame(originalData []byte, msgs []*message) ([]*message, error) {
	jtMsg := jt808.NewJTMessage()
	if err := jtMsg.Decode(originalData); err != nil {
		return msgs, fmt.Errorf("%w [%x]", err, originalData)
	}
	return append(msgs, &message{
		JTMessage:    jtMsg,
		originalData: originalData,
	}), nil
}
