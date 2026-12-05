PROTO_FILES := logcenter.proto
OUTPUT_DIR := ./logcentergen

.PHONY: all clean

all:
	@mkdir -p $(OUTPUT_DIR)
	trpc-open create -p ./logcenter.proto --protodir . --protodir ../../../packages/logship/logshippb --protodir ../../../packages/commonpb --rpconly --nogomod --mock=false -o $(OUTPUT_DIR)

clean:
	rm -f $(OUTPUT_DIR)/*.pb.go $(OUTPUT_DIR)/*.trpc.go
