PROTO_FILES := monitor.proto
OUTPUT_DIR := ./monitorgen
COMMON_PROTO_DIR := ../../../packages/commonpb
HOSTMETRIC_PROTO_DIR := ../../../packages/hostmetricpb
METRICS_PROTO_DIR := ../../../packages/metricspb

.PHONY: all clean

all:
	@mkdir -p $(OUTPUT_DIR)
	@for proto in $(PROTO_FILES); do \
		echo "trpc-open create $$proto"; \
		trpc-open create \
			-p "./$$proto" \
			--protodir . \
			--protodir $(COMMON_PROTO_DIR) \
			--protodir $(HOSTMETRIC_PROTO_DIR) \
			--protodir $(METRICS_PROTO_DIR) \
			--rpconly \
			--nogomod \
			--mock=false \
			-o $(OUTPUT_DIR) || exit 1; \
	done

clean:
	rm -rf $(OUTPUT_DIR)/*.pb.go $(OUTPUT_DIR)/*.trpc.go
