// astc_access_probe.m: every way an app reaches an ASTC texture's contents, with libargbuf's ASTC hooks (astc.m: the
// texture is RGBA8, decoded at upload). The device answers isASTCPixelFormatsSupported YES, so each path must give
// what a GPU with ASTC gives, or refuse without touching the caller's memory:
//   upload    replaceRegion (short form) and blit copyFromBuffer:...toTexture:; the texels (read in a kernel) equal
//             libate's decode of the blocks
//   getBytes  short form with the blocks' bytes per row, long form with padded rows: ASTC blocks (a new encoding of the
//             texels: decoded, they match the reference within the PSNR printed); padding and the bytes after the
//             region untouched
//   blit      copyFromTexture:...toBuffer: (the same blocks, in the buffer once the command buffer completed)
//   views     an ASTC view of the same block size (LDR, sRGB) reports its ASTC format and reads the same texels;
//             one of another block size is nil
//   6x6       libate cannot encode it: getBytes and blit readback are refused and the memory keeps its sentinel
// Host (x86_64 under Rosetta, the hooks installed on the host GPU's classes) and laptop (the driver loads libargbuf).
// Prints "NAME: CORRECT|WRONG (...)" lines and "ALL CORRECT" or "FAILURES"; exit 3 on a failure.
#import <Foundation/Foundation.h>
#import <Metal/Metal.h>
#import <AppleTextureEncoder.h>
#import <objc/runtime.h>
#include <dlfcn.h>
#include <math.h>
#include <stdarg.h>
void agb_astc_install(Class device, Class heap, Class blit, void (*log)(const char *, ...));
static void log_line(const char *f, ...) {
    va_list a; va_start(a, f); fprintf(stderr, "astc: "); vfprintf(stderr, f, a); fputc('\n', stderr); va_end(a);
}
enum { W = 48, H = 48, SENTINEL = 0xA5 };
static id<MTLDevice> d;
static id<MTLCommandQueue> q;
static id<MTLComputePipelineState> reader;
static int fails;

static void report(const char *name, BOOL ok, const char *fmt, ...) {
    char detail[256] = ""; va_list a; va_start(a, fmt); vsnprintf(detail, sizeof detail, fmt, a); va_end(a);
    printf("%s: %s%s%s%s\n", name, ok ? "CORRECT" : "WRONG", *detail ? " (" : "", detail, *detail ? ")" : "");
    fails += !ok;
}

static at_encoder_t encoder(at_block_format_t f) {
    return at_encoder_create(at_texel_format_rgba8_unorm, at_alpha_not_premultiplied, f, at_alpha_not_premultiplied, NULL);
}
// texels of the test image, RGBA8
static void image(uint8_t *img) {
    for (int y = 0; y < H; y++) for (int x = 0; x < W; x++) {
        uint8_t *p = img + 4 * (y * W + x); p[0] = x * 5; p[1] = y * 5; p[2] = (x ^ y) * 4; p[3] = 255 - x;
    }
}
// decode BLOCKS (bx * by, packed) with libate
static void decode(at_encoder_t e, const void *blocks, NSUInteger bx, NSUInteger by, uint8_t *out) {
    void *aligned = NULL; posix_memalign(&aligned, 16, bx * by * 16); memcpy(aligned, blocks, bx * by * 16);
    at_block_buffer_t src = { aligned, bx * 16, bx * by * 16 };
    at_texel_region_t dst = { out, { W, H, 1 }, W * 4, W * H * 4 };
    at_encoder_decompress_texels(e, &src, &dst, at_flags_default);
    free(aligned);
}
static double psnr(const uint8_t *a, const uint8_t *b, int *maxdiff) {
    double se = 0; *maxdiff = 0;
    for (int k = 0; k < W * H * 4; k++) { int v = abs((int)a[k] - (int)b[k]); se += v * v; if (v > *maxdiff) *maxdiff = v; }
    return se ? 10 * log10(255.0 * 255.0 / (se / (W * H * 4))) : INFINITY;
}
// the texels as a kernel reads them
static void texels(id<MTLTexture> t, uint8_t *out) {
    id<MTLBuffer> o = [d newBufferWithLength:W * H * 4 options:MTLResourceStorageModeShared];
    memset(o.contents, 0xEE, o.length);
    id<MTLCommandBuffer> cb = [q commandBuffer]; id<MTLComputeCommandEncoder> ce = [cb computeCommandEncoder];
    [ce setComputePipelineState:reader]; [ce setTexture:t atIndex:0]; [ce setBuffer:o offset:0 atIndex:0];
    [ce dispatchThreads:MTLSizeMake(W, H, 1) threadsPerThreadgroup:MTLSizeMake(8, 8, 1)]; [ce endEncoding];
    [cb commit]; [cb waitUntilCompleted];
    memcpy(out, o.contents, W * H * 4);
}
static id<MTLTexture> astc_texture(MTLPixelFormat pf) {
    MTLTextureDescriptor *td = [MTLTextureDescriptor texture2DDescriptorWithPixelFormat:pf width:W height:H mipmapped:NO];
    td.storageMode = MTLStorageModeManaged; td.usage = MTLTextureUsageShaderRead | MTLTextureUsagePixelFormatView;
    return [d newTextureWithDescriptor:td];
}
static BOOL untouched(const uint8_t *p, NSUInteger n) { for (NSUInteger k = 0; k < n; k++) if (p[k] != SENTINEL) return NO; return YES; }

static void block_format(const char *fname, MTLPixelFormat pf, MTLPixelFormat srgb, MTLPixelFormat other, at_block_format_t af, int bw, int bh) {
    NSUInteger bx = W / bw, by = H / bh, row = bx * 16, size = row * by;
    static uint8_t img[W * H * 4], ref[W * H * 4], got[W * H * 4], back[W * H * 4];
    image(img);
    at_encoder_t e = encoder(af);
    uint8_t *blocks = NULL; posix_memalign((void **)&blocks, 16, size);
    at_texel_region_t src = { img, { W, H, 1 }, W * 4, W * H * 4 };
    at_block_buffer_t dst = { blocks, row, size };
    at_encoder_compress_texels(e, &src, &dst, 0.0f, at_flags_default);
    decode(e, blocks, bx, by, ref);
    char name[128]; int maxd = 0;

    id<MTLTexture> t = astc_texture(pf);
    snprintf(name, sizeof name, "%s upload, replaceRegion", fname);
    if (!t) { report(name, NO, "no texture"); return; }
    [t replaceRegion:MTLRegionMake2D(0, 0, W, H) mipmapLevel:0 withBytes:blocks bytesPerRow:row];
    texels(t, got);
    report(name, !memcmp(got, ref, sizeof got), "reported format %lu", (unsigned long)t.pixelFormat);

    id<MTLTexture> tb = astc_texture(pf);
    id<MTLBuffer> up = [d newBufferWithBytes:blocks length:size options:MTLResourceStorageModeShared];
    id<MTLCommandBuffer> cb = [q commandBuffer]; id<MTLBlitCommandEncoder> bl = [cb blitCommandEncoder];
    [bl copyFromBuffer:up sourceOffset:0 sourceBytesPerRow:row sourceBytesPerImage:size sourceSize:MTLSizeMake(W, H, 1)
             toTexture:tb destinationSlice:0 destinationLevel:0 destinationOrigin:MTLOriginMake(0, 0, 0)];
    [bl synchronizeResource:tb]; [bl endEncoding]; [cb commit]; [cb waitUntilCompleted];
    texels(tb, got);
    snprintf(name, sizeof name, "%s upload, blit", fname);
    report(name, !memcmp(got, ref, sizeof got), "");

    // getBytes, short form, the blocks' own bytes per row; then the bytes after the region
    uint8_t *rb = malloc(size + 64); memset(rb, SENTINEL, size + 64);
    [t getBytes:rb bytesPerRow:row fromRegion:MTLRegionMake2D(0, 0, W, H) mipmapLevel:0];
    decode(e, rb, bx, by, back);
    double p = psnr(back, ref, &maxd);
    snprintf(name, sizeof name, "%s getBytes", fname);
    report(name, p >= 30 && untouched(rb + size, 64), "decoded: PSNR %.1f dB, max difference %d; after the region %s", p, maxd,
           untouched(rb + size, 64) ? "untouched" : "WRITTEN");
    // long form, rows padded by 32 bytes: the padding keeps its sentinel
    NSUInteger prow = row + 32;
    uint8_t *pb = malloc(prow * by); memset(pb, SENTINEL, prow * by);
    [t getBytes:pb bytesPerRow:prow bytesPerImage:prow * by fromRegion:MTLRegionMake2D(0, 0, W, H) mipmapLevel:0 slice:0];
    BOOL pad = YES; uint8_t *packed = malloc(size);
    for (NSUInteger y = 0; y < by; y++) { memcpy(packed + y * row, pb + y * prow, row); pad = pad && untouched(pb + y * prow + row, 32); }
    decode(e, packed, bx, by, back); p = psnr(back, ref, &maxd);
    snprintf(name, sizeof name, "%s getBytes, padded rows", fname);
    report(name, p >= 30 && pad, "PSNR %.1f dB; padding %s", p, pad ? "untouched" : "WRITTEN");

    // blit readback into a buffer
    id<MTLBuffer> out = [d newBufferWithLength:size + 64 options:MTLResourceStorageModeShared];
    memset(out.contents, SENTINEL, out.length);
    cb = [q commandBuffer]; bl = [cb blitCommandEncoder];
    [bl copyFromTexture:t sourceSlice:0 sourceLevel:0 sourceOrigin:MTLOriginMake(0, 0, 0) sourceSize:MTLSizeMake(W, H, 1)
               toBuffer:out destinationOffset:0 destinationBytesPerRow:row destinationBytesPerImage:size];
    [bl endEncoding]; [cb commit]; [cb waitUntilCompleted];
    decode(e, out.contents, bx, by, back); p = psnr(back, ref, &maxd);
    snprintf(name, sizeof name, "%s blit readback", fname);
    report(name, cb.status == MTLCommandBufferStatusCompleted && p >= 30 && untouched((uint8_t *)out.contents + size, 64),
           "status %ld, PSNR %.1f dB, after the region %s", (long)cb.status, p, untouched((uint8_t *)out.contents + size, 64) ? "untouched" : "WRITTEN");

    // views
    id<MTLTexture> v = [t newTextureViewWithPixelFormat:pf];
    if (v) texels(v, got);
    snprintf(name, sizeof name, "%s view, same format", fname);
    report(name, v && v.pixelFormat == pf && !memcmp(got, ref, sizeof got), "%s, reported %lu", v ? "made" : "nil", (unsigned long)v.pixelFormat);
    id<MTLTexture> vs = [t newTextureViewWithPixelFormat:srgb textureType:MTLTextureType2D levels:NSMakeRange(0, 1) slices:NSMakeRange(0, 1)];
    snprintf(name, sizeof name, "%s view, sRGB", fname);
    report(name, vs && vs.pixelFormat == srgb, "%s, reported %lu", vs ? "made" : "nil", (unsigned long)vs.pixelFormat);
    id<MTLTexture> vo = [t newTextureViewWithPixelFormat:other];
    snprintf(name, sizeof name, "%s view, another block size", fname);
    report(name, vo == nil, "%s", vo ? "made" : "nil");
    free(rb); free(pb); free(packed); free(blocks);
}

int main(void) { @autoreleasepool {
    setvbuf(stdout, NULL, _IONBF, 0);
    d = MTLCreateSystemDefaultDevice(); q = [d newCommandQueue];
    id<MTLBlitCommandEncoder> b0 = [[q commandBuffer] blitCommandEncoder]; Class blit = object_getClass(b0); [b0 endEncoding];
    if (strcmp(class_getName(object_getClass(d)), "MTLIGAccelDevice") != 0) agb_astc_install(object_getClass(d), Nil, blit, log_line);
    else {   // this program links libargbuf, so it was loaded before the driver: install as the driver would (probe17)
        void (*install)(void) = dlsym(RTLD_DEFAULT, "agb_install");
        if (install) install();
        printf("device %s: libargbuf %s\n", d.name.UTF8String, install ? "installed" : "MISSING");
    }
    NSError *err = nil;
    id<MTLLibrary> lib = [d newLibraryWithSource:@"#include <metal_stdlib>\nusing namespace metal;\n"
        "kernel void k(texture2d<float, access::read> t [[texture(0)]], device uchar4 *o [[buffer(0)]], uint2 g [[thread_position_in_grid]]) {\n"
        "  if (g.x < 48 && g.y < 48) o[g.y * 48 + g.x] = uchar4(round(saturate(t.read(g)) * 255.0)); }\n" options:nil error:&err];
    reader = [d newComputePipelineStateWithFunction:[lib newFunctionWithName:@"k"] error:&err];
    if (!reader) { printf("kernel: %s\n", err.localizedDescription.UTF8String); return 1; }

    block_format("4x4", MTLPixelFormatASTC_4x4_LDR, MTLPixelFormatASTC_4x4_sRGB, MTLPixelFormatASTC_8x8_LDR, at_block_format_astc_4x4_ldr, 4, 4);
    block_format("8x8", MTLPixelFormatASTC_8x8_LDR, MTLPixelFormatASTC_8x8_sRGB, MTLPixelFormatASTC_4x4_LDR, at_block_format_astc_8x8_ldr, 8, 8);

    // 6x6: void-extent blocks of one colour (255 64 0 255); libate decodes them but cannot encode 6x6
    {
        NSUInteger bx = W / 6, by = H / 6, row = bx * 16, size = row * by;
        uint8_t *blocks = malloc(size), got[W * H * 4];
        for (NSUInteger k = 0; k < bx * by; k++) {
            uint64_t lo = 0xFFFFFFFFFFFFFDFCull, hi = 0xFFFF000040400000ull | 0xFFFF;
            memcpy(blocks + k * 16, &lo, 8); memcpy(blocks + k * 16 + 8, &hi, 8);
        }
        id<MTLTexture> t = astc_texture(MTLPixelFormatASTC_6x6_LDR);
        [t replaceRegion:MTLRegionMake2D(0, 0, W, H) mipmapLevel:0 withBytes:blocks bytesPerRow:row];
        texels(t, got);
        int ok = 0; for (int k = 0; k < W * H; k++) ok += got[4 * k] == 255 && got[4 * k + 1] == 64 && got[4 * k + 2] == 0 && got[4 * k + 3] == 255;
        report("6x6 upload, replaceRegion", t && ok == W * H, "%d of %d texels the colour", ok, W * H);
        uint8_t *rb = malloc(size); memset(rb, SENTINEL, size);
        [t getBytes:rb bytesPerRow:row fromRegion:MTLRegionMake2D(0, 0, W, H) mipmapLevel:0];
        report("6x6 getBytes refused, memory untouched", untouched(rb, size), "");
        id<MTLBuffer> out = [d newBufferWithLength:size options:MTLResourceStorageModeShared];
        memset(out.contents, SENTINEL, size);
        id<MTLCommandBuffer> cb = [q commandBuffer]; id<MTLBlitCommandEncoder> bl = [cb blitCommandEncoder];
        [bl copyFromTexture:t sourceSlice:0 sourceLevel:0 sourceOrigin:MTLOriginMake(0, 0, 0) sourceSize:MTLSizeMake(W, H, 1)
                   toBuffer:out destinationOffset:0 destinationBytesPerRow:row destinationBytesPerImage:size];
        [bl endEncoding]; [cb commit]; [cb waitUntilCompleted];
        report("6x6 blit readback refused, buffer untouched", untouched(out.contents, size), "status %ld", (long)cb.status);
        free(rb); free(blocks);
    }
    printf("%s\n", fails ? "FAILURES" : "ALL CORRECT");
    return fails ? 3 : 0;
} }
