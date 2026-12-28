package oldnames_test

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protodesc"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/reflect/protoregistry"
	"google.golang.org/protobuf/types/descriptorpb"

	producerv1 "github.com/osvaldoandrade/codeq/pkg/api/codeq/producer/v1"
	workerv1 "github.com/osvaldoandrade/codeq/pkg/api/codeq/worker/v1"
	"github.com/osvaldoandrade/codeq/pkg/api/producerpb"
	"github.com/osvaldoandrade/codeq/pkg/api/workerpb"
)

// missing compares two files and returns what of the old one is not in the new
// one, or is there in another way: each message, field and method, by name and by
// what it is on the wire.
func missing(old, current protoreflect.FileDescriptor) []string {
	var problems []string
	for i := range old.Messages().Len() {
		was := old.Messages().Get(i)
		is := current.Messages().ByName(was.Name())
		if is == nil {
			problems = append(problems, string(was.Name())+": there is no such message")
			continue
		}
		problems = append(problems, missingFields(was, is)...)
	}
	for i := range old.Services().Len() {
		was := old.Services().Get(i)
		is := current.Services().ByName(was.Name())
		if is == nil {
			problems = append(problems, string(was.Name())+": there is no such service")
			continue
		}
		for j := range was.Methods().Len() {
			method := was.Methods().Get(j)
			problems = append(problems, differs(string(was.Name())+"."+string(method.Name()), methodShape(method), methodShape(is.Methods().ByName(method.Name())))...)
		}
	}
	return problems
}

func missingFields(was, is protoreflect.MessageDescriptor) []string {
	var problems []string
	for i := range was.Fields().Len() {
		field := was.Fields().Get(i)
		if is.ReservedRanges().Has(field.Number()) {
			continue // see TestWhatV1SaysInAnotherFieldIsTranslated
		}
		where := fmt.Sprintf("%s.%s = %d", was.Name(), field.Name(), field.Number())
		problems = append(problems, differs(where, fieldShape(field), fieldShape(is.Fields().ByNumber(field.Number())))...)
	}
	return problems
}

func differs(where, was, is string) []string {
	if was == is {
		return nil
	}
	return []string{fmt.Sprintf("%s: %s in the old file, %s in v1", where, was, is)}
}

// fieldShape is what a field is to a client: its name, its type, how many values
// it has and the oneof it belongs to. The message of a map has a key and a value.
func fieldShape(field protoreflect.FieldDescriptor) string {
	if field == nil {
		return "nothing"
	}
	kind := field.Kind().String()
	switch {
	case field.IsMap():
		kind = "map of " + fieldShape(field.MapKey()) + " to " + fieldShape(field.MapValue())
	case field.Message() != nil:
		kind = typeName(field.Message())
	case field.Enum() != nil:
		kind = typeName(field.Enum())
	}
	shape := fmt.Sprintf("%s %s %s", field.Cardinality(), kind, field.Name())
	if field.HasPresence() {
		shape += " with presence"
	}
	if group := field.ContainingOneof(); group != nil {
		shape += " in " + string(group.Name())
	}
	return shape
}

func methodShape(method protoreflect.MethodDescriptor) string {
	if method == nil {
		return "nothing"
	}
	return fmt.Sprintf("%s (streaming %t) returns %s (streaming %t)",
		typeName(method.Input()), method.IsStreamingClient(), typeName(method.Output()), method.IsStreamingServer())
}

// typeName leaves out the package when it is one of ours: that is the difference
// the two files are meant to have.
func typeName(d protoreflect.Descriptor) string {
	if strings.HasPrefix(string(d.FullName()), "google.protobuf.") {
		return string(d.FullName())
	}
	return string(d.Name())
}

func TestV1HasEverythingOfTheOldPackages(t *testing.T) {
	t.Parallel()
	for _, files := range [][2]protoreflect.FileDescriptor{
		{workerpb.File_workerpb_proto, workerv1.File_codeq_worker_v1_worker_proto},
		{producerpb.File_producerpb_proto, producerv1.File_codeq_producer_v1_producer_proto},
	} {
		if files[0].Messages().Len() == 0 || files[0].Services().Len() != 1 {
			t.Fatalf("%s has no message or no service", files[0].Path())
		}
		for _, problem := range missing(files[0], files[1]) {
			t.Errorf("%s has to have what %s has: %s", files[1].Path(), files[0].Path(), problem)
		}
	}
}

// changed returns workerpb.proto as it would be after an edit.
func changed(t *testing.T, edit func(*descriptorpb.FileDescriptorProto)) protoreflect.FileDescriptor {
	t.Helper()
	file, ok := proto.Clone(protodesc.ToFileDescriptorProto(workerpb.File_workerpb_proto)).(*descriptorpb.FileDescriptorProto)
	if !ok {
		t.Fatal("a clone of a file is not a file")
	}
	edit(file)
	descriptor, err := protodesc.NewFile(file, protoregistry.GlobalFiles)
	if err != nil {
		t.Fatalf("the edited file: %v", err)
	}
	return descriptor
}

func messageOf(file *descriptorpb.FileDescriptorProto, name string) *descriptorpb.DescriptorProto {
	i := slices.IndexFunc(file.MessageType, func(m *descriptorpb.DescriptorProto) bool { return m.GetName() == name })
	return file.MessageType[i]
}

func TestAChangeOfAnOldFileThatV1DoesNotHaveIsFound(t *testing.T) {
	t.Parallel()
	for name, test := range map[string]struct {
		edit func(*descriptorpb.FileDescriptorProto)
		want string
	}{
		"nothing": {func(*descriptorpb.FileDescriptorProto) {}, ""},
		"a new message": {func(file *descriptorpb.FileDescriptorProto) {
			file.MessageType = append(file.MessageType, &descriptorpb.DescriptorProto{Name: proto.String("Novelty")})
		}, "Novelty: there is no such message"},
		"a new field": {func(file *descriptorpb.FileDescriptorProto) {
			ready := messageOf(file, "Ready")
			ready.Field = append(ready.Field, &descriptorpb.FieldDescriptorProto{
				Name: proto.String("novelty"), Number: proto.Int32(500),
				Type:  descriptorpb.FieldDescriptorProto_TYPE_STRING.Enum(),
				Label: descriptorpb.FieldDescriptorProto_LABEL_OPTIONAL.Enum(),
			})
		}, "Ready.novelty = 500: optional string novelty in the old file, nothing in v1"},
		"another number": {func(file *descriptorpb.FileDescriptorProto) {
			messageOf(file, "Abandon").Field[0].Number = proto.Int32(500)
		}, "Abandon.task_id = 500: optional string task_id in the old file, nothing in v1"},
		"another type": {func(file *descriptorpb.FileDescriptorProto) {
			messageOf(file, "Abandon").Field[0].Type = descriptorpb.FieldDescriptorProto_TYPE_BYTES.Enum()
		}, "Abandon.task_id = 1: optional bytes task_id in the old file, optional string task_id in v1"},
		"another service": {func(file *descriptorpb.FileDescriptorProto) {
			file.Service[0].Name = proto.String("Novelty")
		}, "Novelty: there is no such service"},
		"a method that does not stream": {func(file *descriptorpb.FileDescriptorProto) {
			file.Service[0].Method[0].ServerStreaming = proto.Bool(false)
		}, "WorkerStream.Stream: WorkerEvent (streaming true) returns ServerEvent (streaming false) in the old file, WorkerEvent (streaming true) returns ServerEvent (streaming true) in v1"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			problems := missing(changed(t, test.edit), workerv1.File_codeq_worker_v1_worker_proto)
			if got := strings.Join(problems, "\n"); got != test.want {
				t.Fatalf("found %q, want %q", got, test.want)
			}
		})
	}
}
