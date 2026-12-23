package api

import (
	"context"
	"errors"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/iotdataplane"
	"github.com/aws/aws-sdk-go-v2/service/iotdataplane/types"
)

// IoT is the DoorLink on AWS IoT Core's data plane (HTTPS, so the Lambda
// needs no MQTT connection of its own).
type IoT struct {
	Client    *iotdataplane.Client
	ThingName string
}

func (i *IoT) Publish(ctx context.Context, topic string, payload []byte) error {
	_, err := i.Client.Publish(ctx, &iotdataplane.PublishInput{
		Topic:   aws.String(topic),
		Payload: payload,
		Qos:     1,
	})
	return err
}

// PublishRetained publishes a retained message: IoT Core keeps the last one
// and hands it to every new subscriber (the Pi, on each connect).
func (i *IoT) PublishRetained(ctx context.Context, topic string, payload []byte) error {
	_, err := i.Client.Publish(ctx, &iotdataplane.PublishInput{
		Topic:   aws.String(topic),
		Payload: payload,
		Qos:     1,
		Retain:  true,
	})
	return err
}

func (i *IoT) Shadow(ctx context.Context) ([]byte, error) {
	out, err := i.Client.GetThingShadow(ctx, &iotdataplane.GetThingShadowInput{
		ThingName: aws.String(i.ThingName),
	})
	var nf *types.ResourceNotFoundException
	if errors.As(err, &nf) {
		return nil, ErrNoShadow
	}
	if err != nil {
		return nil, err
	}
	return out.Payload, nil
}
