// probe17.m: ASTC 8x8 textures on the HD 4000 (libargbuf's astc.m: created as RGBA8, decoded at upload). Encodes a
// test image with libate, uploads it with replaceRegion and with a blit, reads the texels in a kernel and compares them
// to libate's own decode of the same blocks. (getBytes gives ASTC blocks, as on a GPU with ASTC: tests/astc_access_probe.m.)
// Run: ./probe17 with libargbuf loaded by the driver (or DYLD_INSERT_LIBRARIES=.../libargbuf.dylib)
#import <Foundation/Foundation.h>
#import <Metal/Metal.h>
#import <AppleTextureEncoder.h>
#import <dlfcn.h>
enum { W = 64, H = 48 };
int main(void) { @autoreleasepool {
    id<MTLDevice> d = MTLCreateSystemDefaultDevice(); id<MTLCommandQueue> q = [d newCommandQueue];
    void (*install)(void) = dlsym(RTLD_DEFAULT, "agb_install"); if (install) install();
    NSError *kerr = nil;
    id<MTLLibrary> lib = [d newLibraryWithSource:@"#include <metal_stdlib>\nusing namespace metal;\n"
        "kernel void k(texture2d<float, access::read> t [[texture(0)]], device uchar4 *o [[buffer(0)]], uint2 g [[thread_position_in_grid]]) {\n"
        "  if (g.x < 64 && g.y < 48) o[g.y * 64 + g.x] = uchar4(round(saturate(t.read(g)) * 255.0)); }\n" options:nil error:&kerr];
    id<MTLComputePipelineState> reader = [d newComputePipelineStateWithFunction:[lib newFunctionWithName:@"k"] error:&kerr];
    if (!reader) { printf("kernel: %s\n", kerr.localizedDescription.UTF8String); return 1; }
    static uint8_t img[W * H * 4], ref[W * H * 4], got[W * H * 4];
    for (int y = 0; y < H; y++) for (int x = 0; x < W; x++) {
        uint8_t *p = img + 4 * (y * W + x); p[0] = x * 4; p[1] = y * 5; p[2] = (x ^ y) * 3; p[3] = 255;
    }
    at_encoder_t e = at_encoder_create(at_texel_format_rgba8_unorm, at_alpha_not_premultiplied, at_block_format_astc_8x8_ldr,
                                       at_alpha_not_premultiplied, NULL);
    enum { BX = W / 8, BY = H / 8 };
    static uint8_t blocks[BX * BY * 16] __attribute__((aligned(16)));
    at_texel_region_t src = { img, { W, H, 1 }, W * 4, W * H * 4 };
    at_block_buffer_t dst = { blocks, BX * 16, BX * BY * 16 };
    float err = at_encoder_compress_texels(e, &src, &dst, 0.0f, at_flags_default);
    at_texel_region_t rr = { ref, { W, H, 1 }, W * 4, W * H * 4 };
    at_encoder_decompress_texels(e, &dst, &rr, at_flags_default);
    printf("encoded %dx%d to ASTC 8x8 (error %g)\n", W, H, err);
    int fails = 0;
    for (int path = 0; path < 2; path++) {
        MTLTextureDescriptor *td = [MTLTextureDescriptor texture2DDescriptorWithPixelFormat:MTLPixelFormatASTC_8x8_LDR width:W height:H mipmapped:NO];
        td.storageMode = MTLStorageModeManaged; td.usage = MTLTextureUsageShaderRead;
        id<MTLTexture> t = [d newTextureWithDescriptor:td];
        printf("%s: texture %s pixelFormat %lu\n", path ? "blit" : "replaceRegion", t ? "OK" : "nil", (unsigned long)t.pixelFormat);
        if (!t) { fails++; continue; }
        id<MTLCommandBuffer> cb = [q commandBuffer];
        if (path == 0) [t replaceRegion:MTLRegionMake2D(0, 0, W, H) mipmapLevel:0 withBytes:blocks bytesPerRow:BX * 16];
        else {
            id<MTLBuffer> b = [d newBufferWithBytes:blocks length:sizeof blocks options:MTLResourceStorageModeShared];
            id<MTLBlitCommandEncoder> bl = [cb blitCommandEncoder];
            [bl copyFromBuffer:b sourceOffset:0 sourceBytesPerRow:BX * 16 sourceBytesPerImage:sizeof blocks sourceSize:MTLSizeMake(W, H, 1)
                     toTexture:t destinationSlice:0 destinationLevel:0 destinationOrigin:MTLOriginMake(0, 0, 0)];
            [bl endEncoding];
        }
        id<MTLBuffer> out = [d newBufferWithLength:sizeof got options:MTLResourceStorageModeShared];
        id<MTLComputeCommandEncoder> ce = [cb computeCommandEncoder];
        [ce setComputePipelineState:reader]; [ce setTexture:t atIndex:0]; [ce setBuffer:out offset:0 atIndex:0];
        [ce dispatchThreads:MTLSizeMake(W, H, 1) threadsPerThreadgroup:MTLSizeMake(8, 8, 1)]; [ce endEncoding];
        [cb commit]; [cb waitUntilCompleted];
        memcpy(got, out.contents, sizeof got);
        int bad = 0; for (int k = 0; k < W * H * 4; k++) bad += got[k] != ref[k];
        printf("%s: %s (%d of %d bytes differ from libate's decode)\n", path ? "blit" : "replaceRegion", bad ? "WRONG" : "CORRECT", bad, W * H * 4);
        fails += bad != 0;
    }
    return fails ? 3 : 0;
} }
