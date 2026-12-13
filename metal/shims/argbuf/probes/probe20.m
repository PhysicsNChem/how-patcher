// probe20.m: sampler states through argument buffers (libargbuf's sampler range) against the function's own sampler
// and against Metal's definition, in a kernel and a fragment function on the HD 4000.
// A 4x1 RGBA8 texture (texel i: r = i/3, g = 1 - i/3, b = 0.5, a = 1) is sampled at 8 coordinates in and around
// [0, 1] (pixel coordinates: around [0, 4]) with one sampler state; the result of each path is compared with the
// value Metal defines for that state (address mode, filter, coordinate space, border colour). For its own samplers the
// IGIL target emits per-sampler state where the hardware needs help (kernels: SAMPLER_NORMALIZED_COORDS and
// SAMPLER_ADDRESS_MODE constants); an argument-buffer sampler is known only at draw time.
// usage: probe20 [STATE]: one state (0..N-1) per process, since argbuf has 6 sampler handles per process; no argument:
// list the states. Prints "STATE PATH: CORRECT|WRONG (...)" lines; exit 3 on a WRONG.
// Run on the laptop (libargbuf loaded by the driver): for i in $(./probe20 | cut -f1); do ./probe20 $i; done
#import <Foundation/Foundation.h>
#import <Metal/Metal.h>
#import <dlfcn.h>
#include <math.h>
#include <stdlib.h>

typedef struct { const char *name; MTLSamplerMinMagFilter filter; MTLSamplerAddressMode mode; MTLSamplerBorderColor border; BOOL pixel; } State;
static const State states[] = {
    { "clamp-to-edge linear", MTLSamplerMinMagFilterLinear, MTLSamplerAddressModeClampToEdge, 0, NO },
    { "clamp-to-edge nearest", MTLSamplerMinMagFilterNearest, MTLSamplerAddressModeClampToEdge, 0, NO },
    { "repeat linear", MTLSamplerMinMagFilterLinear, MTLSamplerAddressModeRepeat, 0, NO },
    { "repeat nearest", MTLSamplerMinMagFilterNearest, MTLSamplerAddressModeRepeat, 0, NO },
    { "mirror-repeat linear", MTLSamplerMinMagFilterLinear, MTLSamplerAddressModeMirrorRepeat, 0, NO },
    { "mirror-clamp-to-edge linear", MTLSamplerMinMagFilterLinear, MTLSamplerAddressModeMirrorClampToEdge, 0, NO },
    { "clamp-to-zero linear", MTLSamplerMinMagFilterLinear, MTLSamplerAddressModeClampToZero, 0, NO },
    { "clamp-to-zero nearest", MTLSamplerMinMagFilterNearest, MTLSamplerAddressModeClampToZero, 0, NO },
    { "border transparent black linear", MTLSamplerMinMagFilterLinear, MTLSamplerAddressModeClampToBorderColor, MTLSamplerBorderColorTransparentBlack, NO },
    { "border opaque black nearest", MTLSamplerMinMagFilterNearest, MTLSamplerAddressModeClampToBorderColor, MTLSamplerBorderColorOpaqueBlack, NO },
    { "border opaque white linear", MTLSamplerMinMagFilterLinear, MTLSamplerAddressModeClampToBorderColor, MTLSamplerBorderColorOpaqueWhite, NO },
    { "pixel coordinates clamp-to-edge nearest", MTLSamplerMinMagFilterNearest, MTLSamplerAddressModeClampToEdge, 0, YES },
    { "pixel coordinates clamp-to-edge linear", MTLSamplerMinMagFilterLinear, MTLSamplerAddressModeClampToEdge, 0, YES },
    { "pixel coordinates clamp-to-zero nearest", MTLSamplerMinMagFilterNearest, MTLSamplerAddressModeClampToZero, 0, YES },
};
enum { NSTATES = sizeof states / sizeof *states, N = 8, TW = 4 };
static const float unorm[N] = { -0.7f, -0.2f, 0.05f, 0.2f, 0.45f, 0.8f, 1.1f, 1.6f };
static const float pixel[N] = { -1.5f, -0.25f, 0.5f, 1.2f, 2.5f, 3.9f, 4.5f, 6.0f };

static void texel(int i, float *c) { c[0] = i / 3.0f; c[1] = 1 - i / 3.0f; c[2] = 128 / 255.0f; c[3] = 1; }
// Metal's value at texel index i (an integer, maybe outside 0..3) under the state's address mode
static void fetch(const State *st, int i, float *c) {
    int j = i;
    switch (st->mode) {
    case MTLSamplerAddressModeClampToEdge: j = i < 0 ? 0 : i > TW - 1 ? TW - 1 : i; break;
    case MTLSamplerAddressModeRepeat: j = ((i % TW) + TW) % TW; break;
    case MTLSamplerAddressModeMirrorRepeat: { int m = ((i % (2 * TW)) + 2 * TW) % (2 * TW); j = m < TW ? m : 2 * TW - 1 - m; break; }
    case MTLSamplerAddressModeMirrorClampToEdge: j = i < 0 ? -i - 1 : i; j = j > TW - 1 ? TW - 1 : j; break;
    default:   // clamp to zero, clamp to border colour: texels outside take the constant
        if (i < 0 || i > TW - 1) {
            float z[4] = { 0, 0, 0, 0 };
            if (st->mode == MTLSamplerAddressModeClampToBorderColor && st->border != MTLSamplerBorderColorTransparentBlack) z[3] = 1;
            if (st->mode == MTLSamplerAddressModeClampToBorderColor && st->border == MTLSamplerBorderColorOpaqueWhite) z[0] = z[1] = z[2] = 1;
            memcpy(c, z, sizeof z); return;
        }
    }
    texel(j, c);
}
static void expected(const State *st, float u, float *c) {
    float x = st->pixel ? u : u * TW;   // texel space
    if (st->filter == MTLSamplerMinMagFilterNearest) { fetch(st, (int)floorf(x), c); return; }
    float t = x - 0.5f; int i0 = (int)floorf(t); float f = t - i0, a[4], b[4];
    fetch(st, i0, a); fetch(st, i0 + 1, b);
    for (int k = 0; k < 4; k++) c[k] = a[k] + (b[k] - a[k]) * f;
}

static NSString *src = @
"#include <metal_stdlib>\n"
"using namespace metal;\n"
"struct AS { sampler s [[id(0)]]; };\n"
"kernel void kown(texture2d<float> t [[texture(0)]], sampler s [[sampler(0)]], constant float *u [[buffer(1)]], device float4 *o [[buffer(2)]], uint i [[thread_position_in_grid]])\n"
"{ o[i] = t.sample(s, float2(u[i], u[8]), level(0)); }\n"
"kernel void kab(texture2d<float> t [[texture(0)]], constant AS &ab [[buffer(0)]], constant float *u [[buffer(1)]], device float4 *o [[buffer(2)]], uint i [[thread_position_in_grid]])\n"
"{ o[i] = t.sample(ab.s, float2(u[i], u[8]), level(0)); }\n"
"struct V { float4 p [[position]]; };\n"
"constant float2 tri[3] = { float2(-1, -1), float2(3, -1), float2(-1, 3) };\n"
"vertex V plain(uint i [[vertex_id]]) { V o; o.p = float4(tri[i], 0, 1); return o; }\n"
"fragment float4 fown(V in [[stage_in]], texture2d<float> t [[texture(0)]], sampler s [[sampler(0)]], constant float *u [[buffer(1)]])\n"
"{ return t.sample(s, float2(u[uint(in.p.x)], u[8]), level(0)); }\n"
"fragment float4 fab(V in [[stage_in]], texture2d<float> t [[texture(0)]], constant AS &ab [[buffer(0)]], constant float *u [[buffer(1)]])\n"
"{ return t.sample(ab.s, float2(u[uint(in.p.x)], u[8]), level(0)); }\n";

static id<MTLDevice> d;
static id<MTLCommandQueue> q;
static int report(const State *st, const char *path, const float *got, const float *coords, BOOL done) {
    float worst = 0; int at = -1;
    for (int i = 0; i < N && done; i++) {
        float e[4]; expected(st, coords[i], e);
        for (int k = 0; k < 4; k++) {
            float g = got[4 * i + k], dv = isfinite(g) ? fabsf(g - e[k]) : INFINITY;
            if (!(dv <= worst)) { worst = dv; at = i; }
        }
    }
    BOOL ok = done && worst <= 2.5f / 255;
    printf("%s %s: %s", st->name, path, ok ? "CORRECT" : "WRONG");
    if (!done) printf(" (command buffer did not complete)\n");
    else if (ok) printf("\n");
    else {
        float e[4]; expected(st, coords[at], e);
        printf(" (at %g got %.3f %.3f %.3f %.3f want %.3f %.3f %.3f %.3f)\n", coords[at], got[4 * at], got[4 * at + 1], got[4 * at + 2],
               got[4 * at + 3], e[0], e[1], e[2], e[3]);
    }
    return !ok;
}

int main(int argc, char **argv) { @autoreleasepool {
    setvbuf(stdout, NULL, _IONBF, 0);
    if (argc < 2) { for (int i = 0; i < NSTATES; i++) printf("%d\t%s\n", i, states[i].name); return 0; }
    int si = atoi(argv[1]); if (si < 0 || si >= NSTATES) return 2;
    const State *st = &states[si];
    d = MTLCreateSystemDefaultDevice(); q = [d newCommandQueue];
    void (*install)(void) = dlsym(RTLD_DEFAULT, "agb_install"); if (install) install(); else printf("libargbuf not loaded\n");
    NSError *e = nil; id<MTLLibrary> lib = [d newLibraryWithSource:src options:nil error:&e];
    if (!lib) { printf("library FAILED %s\n", e.localizedDescription.UTF8String); return 1; }

    MTLTextureDescriptor *td = [MTLTextureDescriptor texture2DDescriptorWithPixelFormat:MTLPixelFormatRGBA8Unorm width:TW height:1 mipmapped:NO];
    id<MTLTexture> tex = [d newTextureWithDescriptor:td];
    uint8_t px[TW * 4];
    for (int i = 0; i < TW; i++) { float c[4]; texel(i, c); for (int k = 0; k < 4; k++) px[4 * i + k] = (uint8_t)lrintf(c[k] * 255); }
    [tex replaceRegion:MTLRegionMake2D(0, 0, TW, 1) mipmapLevel:0 withBytes:px bytesPerRow:sizeof px];

    MTLSamplerDescriptor *sd = [MTLSamplerDescriptor new];
    sd.minFilter = sd.magFilter = st->filter; sd.sAddressMode = sd.tAddressMode = st->mode;
    sd.borderColor = st->border; sd.normalizedCoordinates = !st->pixel; sd.supportArgumentBuffers = YES;
    id<MTLSamplerState> smp = [d newSamplerStateWithDescriptor:sd];
    if (!smp) { printf("%s: sampler FAILED\n", st->name); return 1; }
    const float *coords = st->pixel ? pixel : unorm;
    float ubuf[N + 1]; memcpy(ubuf, coords, sizeof(float) * N); ubuf[N] = 0.5f;   // row: centre of texel row 0 either way
    id<MTLBuffer> ub = [d newBufferWithBytes:ubuf length:sizeof ubuf options:MTLResourceStorageModeShared];
    int fails = 0;

    for (int ab = 0; ab < 2; ab++) {   // kernel: the function's own sampler, then the argument-buffer one
        id<MTLFunction> fn = [lib newFunctionWithName:ab ? @"kab" : @"kown"];
        id<MTLComputePipelineState> ps = [d newComputePipelineStateWithFunction:fn error:&e];
        if (!ps) { printf("%s kernel pipeline FAILED %s\n", st->name, e.localizedDescription.UTF8String); return 1; }
        id<MTLBuffer> out = [d newBufferWithLength:N * 16 options:MTLResourceStorageModeShared];
        memset(out.contents, 0xFF, out.length);   // NaN until written
        id<MTLBuffer> abuf = nil;
        if (ab) {
            id<MTLArgumentEncoder> enc = [fn newArgumentEncoderWithBufferIndex:0];
            abuf = [d newBufferWithLength:64 options:MTLResourceStorageModeShared];
            [enc setArgumentBuffer:abuf offset:0]; [enc setSamplerState:smp atIndex:0];
        }
        id<MTLCommandBuffer> cb = [q commandBuffer]; id<MTLComputeCommandEncoder> ce = [cb computeCommandEncoder];
        [ce setComputePipelineState:ps]; [ce setTexture:tex atIndex:0];
        if (ab) [ce setBuffer:abuf offset:0 atIndex:0]; else [ce setSamplerState:smp atIndex:0];
        [ce setBuffer:ub offset:0 atIndex:1]; [ce setBuffer:out offset:0 atIndex:2];
        [ce dispatchThreads:MTLSizeMake(N, 1, 1) threadsPerThreadgroup:MTLSizeMake(N, 1, 1)]; [ce endEncoding];
        [cb commit]; [cb waitUntilCompleted];
        fails += report(st, ab ? "kernel, argument-buffer sampler" : "kernel, own sampler", out.contents, coords,
                        cb.status == MTLCommandBufferStatusCompleted);
    }
    for (int ab = 0; ab < 2; ab++) {   // fragment: one pixel per coordinate
        MTLRenderPipelineDescriptor *pd = [MTLRenderPipelineDescriptor new];
        pd.vertexFunction = [lib newFunctionWithName:@"plain"];
        id<MTLFunction> fn = [lib newFunctionWithName:ab ? @"fab" : @"fown"];
        pd.fragmentFunction = fn; pd.colorAttachments[0].pixelFormat = MTLPixelFormatRGBA32Float;
        id<MTLRenderPipelineState> ps = [d newRenderPipelineStateWithDescriptor:pd error:&e];
        if (!ps) { printf("%s render pipeline FAILED %s\n", st->name, e.localizedDescription.UTF8String); return 1; }
        MTLTextureDescriptor *rd = [MTLTextureDescriptor texture2DDescriptorWithPixelFormat:MTLPixelFormatRGBA32Float width:N height:1 mipmapped:NO];
        rd.usage = MTLTextureUsageRenderTarget; rd.storageMode = MTLStorageModeManaged;
        id<MTLTexture> rt = [d newTextureWithDescriptor:rd];
        MTLRenderPassDescriptor *rp = [MTLRenderPassDescriptor renderPassDescriptor];
        rp.colorAttachments[0].texture = rt; rp.colorAttachments[0].loadAction = MTLLoadActionClear;
        rp.colorAttachments[0].clearColor = MTLClearColorMake(-1, -1, -1, -1); rp.colorAttachments[0].storeAction = MTLStoreActionStore;
        id<MTLBuffer> abuf = nil;
        if (ab) {
            id<MTLArgumentEncoder> enc = [fn newArgumentEncoderWithBufferIndex:0];
            abuf = [d newBufferWithLength:64 options:MTLResourceStorageModeShared];
            [enc setArgumentBuffer:abuf offset:0]; [enc setSamplerState:smp atIndex:0];
        }
        id<MTLCommandBuffer> cb = [q commandBuffer]; id<MTLRenderCommandEncoder> re = [cb renderCommandEncoderWithDescriptor:rp];
        [re setRenderPipelineState:ps]; [re setFragmentTexture:tex atIndex:0]; [re setFragmentBuffer:ub offset:0 atIndex:1];
        if (ab) [re setFragmentBuffer:abuf offset:0 atIndex:0]; else [re setFragmentSamplerState:smp atIndex:0];
        [re drawPrimitives:MTLPrimitiveTypeTriangle vertexStart:0 vertexCount:3]; [re endEncoding];
        id<MTLBlitCommandEncoder> be = [cb blitCommandEncoder]; [be synchronizeResource:rt]; [be endEncoding];
        [cb commit]; [cb waitUntilCompleted];
        float got[N * 4]; [rt getBytes:got bytesPerRow:N * 16 fromRegion:MTLRegionMake2D(0, 0, N, 1) mipmapLevel:0];
        fails += report(st, ab ? "fragment, argument-buffer sampler" : "fragment, own sampler", got, coords,
                        cb.status == MTLCommandBufferStatusCompleted);
    }
    return fails ? 3 : 0;
} }
