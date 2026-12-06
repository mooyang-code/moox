package events

import (
	"testing"

	"github.com/mooyang-code/moox/packages/events/eventpb"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protodesc"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/types/descriptorpb"
)

func TestFormatDigestDeterministicAndSensitiveToSchemaChanges(t *testing.T) {
	baseMsg, err := MessagesFormatDigest()
	require.NoError(t, err)
	require.Contains(t, baseMsg, "sha256:")

	againMsg, err := MessagesFormatDigest()
	require.NoError(t, err)
	require.Equal(t, baseMsg, againMsg)

	baseTopo := TopologyFormatDigest()
	require.Contains(t, baseTopo, "sha256:")
	require.Equal(t, baseTopo, TopologyFormatDigest())

	// 修改某条事件的负载字段后，事件消息摘要必须变化。
	reg, err := DefaultRegistry()
	require.NoError(t, err)
	envelope := (&eventpb.EventMessage{}).ProtoReflect().Descriptor()

	buildSpecs := func(overrideName string, overrideDesc protoreflect.MessageDescriptor) []EventDescriptorSpec {
		events := reg.Events()
		out := make([]EventDescriptorSpec, 0, len(events))
		for _, ev := range events {
			desc := ev.NewPayload().ProtoReflect().Descriptor()
			if ev.Name() == overrideName && overrideDesc != nil {
				desc = overrideDesc
			}
			out = append(out, EventDescriptorSpec{
				Name:       ev.Name(),
				Version:    ev.Version(),
				Stream:     ev.Stream(),
				Descriptor: desc,
			})
		}
		return out
	}

	baselineFromSpecs, err := MessagesFormatDigestFromSpecs(envelope, buildSpecs("", nil))
	require.NoError(t, err)
	require.Equal(t, baseMsg, baselineFromSpecs)
	require.Equal(t, baseTopo, TopologyFormatDigestFromSpecs(Streams(), Consumers()))

	// 1. 改事件负载字段：给 DatasetPeriodCompleted 追加一个字段。
	origDesc := DatasetPeriodCompleted.NewPayload().ProtoReflect().Descriptor()
	origFile := protodesc.ToFileDescriptorProto(origDesc.ParentFile())
	modDesc := withExtraProbeField(t, origDesc)

	changedField, err := MessagesFormatDigestFromSpecs(envelope, buildSpecs(DatasetPeriodCompleted.Name(), modDesc))
	require.NoError(t, err)
	require.NotEqual(t, baseMsg, changedField, "事件负载字段变化必须改变事件消息摘要")

	// 2. 改事件负载所在 proto 包名（模拟 3M-3 换包）。
	movedPkg := proto.Clone(origFile).(*descriptorpb.FileDescriptorProto)
	oldPrefix := "." + origFile.GetPackage() + "."
	newPrefix := ".moox.events.v1."
	movedPkg.Package = proto.String("moox.events.v1")
	for _, msg := range movedPkg.MessageType {
		for _, field := range msg.Field {
			if tn := field.GetTypeName(); len(tn) > len(oldPrefix) && tn[:len(oldPrefix)] == oldPrefix {
				field.TypeName = proto.String(newPrefix + tn[len(oldPrefix):])
			}
		}
	}
	movedFile, err := protodesc.NewFile(movedPkg, nil)
	require.NoError(t, err)
	movedDesc := movedFile.Messages().ByName(origDesc.Name())
	require.NotNil(t, movedDesc)

	changedPkg, err := MessagesFormatDigestFromSpecs(envelope, buildSpecs(DatasetPeriodCompleted.Name(), movedDesc))
	require.NoError(t, err)
	require.NotEqual(t, baseMsg, changedPkg, "事件负载换包必须改变事件消息摘要")

	// 3. 只改 Stream 的容量、保留期、描述等运行参数，拓扑摘要必须不变。
	tunedStreams := Streams()
	tunedStreams[0].MaxAge *= 2
	tunedStreams[0].MaxBytes *= 4
	tunedStreams[0].Description = "adjusted runtime description"
	require.Equal(t, baseTopo, TopologyFormatDigestFromSpecs(tunedStreams, Consumers()),
		"只调整 Stream 容量/保留期/描述不应改变拓扑摘要")

	// 4. 改 Stream 名称、主题或保留策略（WorkQueue）必须改变 EventBus 拓扑摘要。
	renamedStreams := Streams()
	renamedStreams[0].Name += "_V2"
	require.NotEqual(t, baseTopo, TopologyFormatDigestFromSpecs(renamedStreams, Consumers()), "Stream 名称变化必须改变拓扑摘要")

	changedSubjects := Streams()
	changedSubjects[0].Subjects = append(changedSubjects[0].Subjects, "moox.probe.v1.>")
	require.NotEqual(t, baseTopo, TopologyFormatDigestFromSpecs(changedSubjects, Consumers()), "Stream 主题变化必须改变拓扑摘要")

	changedRetention := Streams()
	changedRetention[0].WorkQueue = !changedRetention[0].WorkQueue
	require.NotEqual(t, baseTopo, TopologyFormatDigestFromSpecs(changedRetention, Consumers()), "Stream 保留策略变化必须改变拓扑摘要")

	// 5. 改消费者名称或过滤主题必须改变 EventBus 拓扑摘要。
	consumers := Consumers()
	consumers[0].name += "_v2"
	require.NotEqual(t, baseTopo, TopologyFormatDigestFromSpecs(Streams(), consumers), "消费者名称变化必须改变拓扑摘要")

	changedFilterConsumers := Consumers()
	changedFilterConsumers[0].events = append(changedFilterConsumers[0].events, InstrumentDelistScheduled)
	require.NotEqual(t, baseTopo, TopologyFormatDigestFromSpecs(Streams(), changedFilterConsumers), "消费者过滤主题变化必须改变拓扑摘要")
}

// storage-primary 的事件摘要只覆盖信封与 DatasetPeriodCompleted：等于只用这一条事件算出的摘要、不同于全量摘要，
// 别的事件增删改都不波及它；DatasetPeriodCompleted 负载变化仍必须改变它。
func TestStorageMessagesFormatDigestCoversOnlyDatasetPeriodCompleted(t *testing.T) {
	storage, err := StorageMessagesFormatDigest()
	require.NoError(t, err)
	require.Contains(t, storage, "sha256:")
	again, err := StorageMessagesFormatDigest()
	require.NoError(t, err)
	require.Equal(t, storage, again)

	envelope := (&eventpb.EventMessage{}).ProtoReflect().Descriptor()
	dpcSpecs := func(desc protoreflect.MessageDescriptor) []EventDescriptorSpec {
		return []EventDescriptorSpec{{
			Name:       DatasetPeriodCompleted.Name(),
			Version:    DatasetPeriodCompleted.Version(),
			Stream:     DatasetPeriodCompleted.Stream(),
			Descriptor: desc,
		}}
	}
	origDesc := DatasetPeriodCompleted.NewPayload().ProtoReflect().Descriptor()
	onlyDPC, err := MessagesFormatDigestFromSpecs(envelope, dpcSpecs(origDesc))
	require.NoError(t, err)
	require.Equal(t, onlyDPC, storage)

	full, err := MessagesFormatDigest()
	require.NoError(t, err)
	require.NotEqual(t, full, storage, "storage-primary 的事件摘要不应包含别的事件")

	changed, err := MessagesFormatDigestFromSpecs(envelope, dpcSpecs(withExtraProbeField(t, origDesc)))
	require.NoError(t, err)
	require.NotEqual(t, storage, changed, "DatasetPeriodCompleted 负载字段变化必须改变 storage-primary 的事件摘要")
}

// withExtraProbeField 返回给 desc 追加一个 string 字段后的消息描述符，用来模拟事件负载字段变化。
func withExtraProbeField(t *testing.T, desc protoreflect.MessageDescriptor) protoreflect.MessageDescriptor {
	t.Helper()
	file := protodesc.ToFileDescriptorProto(desc.ParentFile())
	mutated := false
	for _, msg := range file.MessageType {
		if msg.GetName() == string(desc.Name()) {
			msg.Field = append(msg.Field, &descriptorpb.FieldDescriptorProto{
				Name:     proto.String("extra_probe_field"),
				Number:   proto.Int32(99),
				Label:    descriptorpb.FieldDescriptorProto_LABEL_OPTIONAL.Enum(),
				Type:     descriptorpb.FieldDescriptorProto_TYPE_STRING.Enum(),
				JsonName: proto.String("extraProbeField"),
			})
			mutated = true
		}
	}
	require.True(t, mutated)
	modFile, err := protodesc.NewFile(file, nil)
	require.NoError(t, err)
	modDesc := modFile.Messages().ByName(desc.Name())
	require.NotNil(t, modDesc)
	return modDesc
}
