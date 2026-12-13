// probe19.m: samplers stored in argument buffers, used by render functions on the HD 4000 (probe12 covers kernels).
// A 2x1 texture (texel 0 = 0, texel 1 = 1) sampled at x = 0.625: linear filtering gives 0.75, nearest gives 1, and a
// sample that used no valid sampler state gives 0, so the result shows which sampler state the GPU used. A full-screen triangle into a 4x4 RGBA32Float target, read back:
//   fragment, implicit LOD    ab.t.sample(ab.s, uv)             in the fragment function
//   fragment, level(0)        ab.t.sample(ab.s, uv, level(0))   in the fragment function
//   vertex, level(0)          the same in the vertex function, passed to the fragment function
// each with a linear and a nearest sampler (two sampler handles, so two entries of argbuf's sampler range), a fragment
// function that samples two argument buffers with different samplers, an argument-buffer texture sampled with the
// function's own sampler, the function's own texture sampled with an argument-buffer sampler (fragment and vertex,
// both handles; and beside a sampler of its own), and controls without argument buffers (own texture and sampler,
// sampler slots 0 to 15).
// Weather's clouds (VFX particle_quad_frag) sample their textures this way; before the iCBE wrapper named the samplers
// in the texture range's SAMPLER_NUM, every argument-buffer sample in a render function returned 0 (2026-12-13).
// A case fails on a wrong or non-finite pixel and on a command buffer that does not complete.
// Run on the laptop (libargbuf loaded by the driver): ./probe19
#import <Foundation/Foundation.h>
#import <Metal/Metal.h>
#import <dlfcn.h>
static NSString *src = @
"#include <metal_stdlib>\n"
"using namespace metal;\n"
"struct AS { texture2d<float> t [[id(0)]]; sampler s [[id(1)]]; };\n"
"struct V { float4 p [[position]]; float v; };\n"
"constant float2 tri[3] = { float2(-1, -1), float2(3, -1), float2(-1, 3) };\n"
"vertex V plain(uint i [[vertex_id]]) { V o; o.p = float4(tri[i], 0, 1); o.v = 0; return o; }\n"
"vertex V vsample(uint i [[vertex_id]], constant AS &ab [[buffer(0)]])\n"
"{ V o; o.p = float4(tri[i], 0, 1); o.v = ab.t.sample(ab.s, float2(0.625, 0.5), level(0)).r; return o; }\n"
"fragment float4 implicit(V in [[stage_in]], constant AS &ab [[buffer(0)]]) { return float4(ab.t.sample(ab.s, float2(0.625, 0.5)).r, 0, 0, 1); }\n"
"fragment float4 level0(V in [[stage_in]], constant AS &ab [[buffer(0)]]) { return float4(ab.t.sample(ab.s, float2(0.625, 0.5), level(0)).r, 0, 0, 1); }\n"
"fragment float4 passed(V in [[stage_in]]) { return float4(in.v, 0, 0, 1); }\n"
"struct AT { texture2d<float> t [[id(0)]]; };\n"
"fragment float4 abtexown(V in [[stage_in]], constant AT &ab [[buffer(0)]], sampler s [[sampler(3)]]) { return float4(ab.t.sample(s, float2(0.625, 0.5)).r, 0, 0, 1); }\n"
"fragment float4 own0(V in [[stage_in]], texture2d<float> t [[texture(0)]], sampler s [[sampler(0)]]) { return float4(t.sample(s, float2(0.625, 0.5)).r, 0, 0, 1); }\n"
"fragment float4 own9(V in [[stage_in]], texture2d<float> t [[texture(0)]], sampler s [[sampler(9)]]) { return float4(t.sample(s, float2(0.625, 0.5)).r, 0, 0, 1); }\n"
"fragment float4 own10(V in [[stage_in]], texture2d<float> t [[texture(0)]], sampler s [[sampler(10)]]) { return float4(t.sample(s, float2(0.625, 0.5)).r, 0, 0, 1); }\n"
"fragment float4 own15(V in [[stage_in]], texture2d<float> t [[texture(0)]], sampler s [[sampler(15)]]) { return float4(t.sample(s, float2(0.625, 0.5)).r, 0, 0, 1); }\n"
"fragment float4 two(V in [[stage_in]], constant AS &a [[buffer(0)]], constant AS &b [[buffer(1)]])\n"
"{ return float4(a.t.sample(a.s, float2(0.625, 0.5)).r + 100 * b.t.sample(b.s, float2(0.625, 0.5)).r, 0, 0, 1); }\n"
"struct ASs { sampler s [[id(0)]]; };\n"
"fragment float4 owntex(V in [[stage_in]], texture2d<float> t [[texture(0)]], constant ASs &ab [[buffer(0)]]) { return float4(t.sample(ab.s, float2(0.625, 0.5)).r, 0, 0, 1); }\n"
"vertex V vowntex(uint i [[vertex_id]], texture2d<float> t [[texture(0)]], constant ASs &ab [[buffer(0)]])\n"
"{ V o; o.p = float4(tri[i], 0, 1); o.v = t.sample(ab.s, float2(0.625, 0.5), level(0)).r; return o; }\n"
"fragment float4 ownboth(V in [[stage_in]], texture2d<float> t [[texture(0)]], sampler s [[sampler(2)]], constant ASs &ab [[buffer(0)]])\n"
"{ return float4(t.sample(s, float2(0.625, 0.5)).r + 100 * t.sample(ab.s, float2(0.625, 0.5)).r, 0, 0, 1); }\n";
static id<MTLDevice> d;
enum { W = 4 };
static id<MTLSamplerState> sampler(BOOL linear) {
    MTLSamplerDescriptor *sd = [MTLSamplerDescriptor new];
    sd.minFilter = sd.magFilter = linear ? MTLSamplerMinMagFilterLinear : MTLSamplerMinMagFilterNearest;
    sd.sAddressMode = sd.tAddressMode = MTLSamplerAddressModeClampToEdge; sd.supportArgumentBuffers = YES;
    return [d newSamplerStateWithDescriptor:sd];
}
static id<MTLRenderPipelineState> pipeline(id<MTLLibrary> lib, NSString *v, NSString *f) {
    MTLRenderPipelineDescriptor *pd = [MTLRenderPipelineDescriptor new];
    pd.vertexFunction = [lib newFunctionWithName:v]; pd.fragmentFunction = [lib newFunctionWithName:f];
    pd.colorAttachments[0].pixelFormat = MTLPixelFormatRGBA32Float;
    NSError *e = nil; id<MTLRenderPipelineState> p = [d newRenderPipelineStateWithDescriptor:pd error:&e];
    if (!p) printf("pipeline %s + %s FAILED: %s\n", v.UTF8String, f.UTF8String, e.localizedDescription.UTF8String);
    return p;
}
// AB for FN's buffer INDEX holding the texture and sampler
static id<MTLBuffer> ab(id<MTLFunction> fn, NSUInteger index, id<MTLTexture> t, id<MTLSamplerState> s) {
    id<MTLArgumentEncoder> enc = [fn newArgumentEncoderWithBufferIndex:index];
    id<MTLBuffer> b = [d newBufferWithLength:64 options:MTLResourceStorageModeShared];
    [enc setArgumentBuffer:b offset:0]; [enc setTexture:t atIndex:0]; [enc setSamplerState:s atIndex:1];
    return b;
}
// AB for FN's buffer 0 holding only a sampler (struct ASs); *handle: the handle argbuf stored for it
static id<MTLBuffer> absampler(id<MTLFunction> fn, id<MTLSamplerState> s, uint32_t *handle) {
    id<MTLArgumentEncoder> enc = [fn newArgumentEncoderWithBufferIndex:0];
    id<MTLBuffer> b = [d newBufferWithLength:64 options:MTLResourceStorageModeShared];
    [enc setArgumentBuffer:b offset:0]; [enc setSamplerState:s atIndex:0];
    memcpy(handle, b.contents, sizeof *handle);
    return b;
}
static int draw(const char *name, id<MTLCommandQueue> q, id<MTLRenderPipelineState> p, void (^bind)(id<MTLRenderCommandEncoder>), float want) {
    MTLTextureDescriptor *td = [MTLTextureDescriptor texture2DDescriptorWithPixelFormat:MTLPixelFormatRGBA32Float width:W height:W mipmapped:NO];
    td.usage = MTLTextureUsageRenderTarget; td.storageMode = MTLStorageModeManaged;
    id<MTLTexture> rt = [d newTextureWithDescriptor:td];
    MTLRenderPassDescriptor *rp = [MTLRenderPassDescriptor renderPassDescriptor];
    rp.colorAttachments[0].texture = rt; rp.colorAttachments[0].loadAction = MTLLoadActionClear;
    rp.colorAttachments[0].clearColor = MTLClearColorMake(-1, -1, -1, -1); rp.colorAttachments[0].storeAction = MTLStoreActionStore;
    id<MTLCommandBuffer> cb = [q commandBuffer]; id<MTLRenderCommandEncoder> re = [cb renderCommandEncoderWithDescriptor:rp];
    [re setRenderPipelineState:p]; bind(re); [re drawPrimitives:MTLPrimitiveTypeTriangle vertexStart:0 vertexCount:3]; [re endEncoding];
    id<MTLBlitCommandEncoder> be = [cb blitCommandEncoder]; [be synchronizeResource:rt]; [be endEncoding];
    [cb commit]; [cb waitUntilCompleted];
    if (cb.status != MTLCommandBufferStatusCompleted) {   // the target holds no result of this draw
        printf("%s: FAILED (command buffer status %ld: %s)\n", name, (long)cb.status, cb.error.localizedDescription.UTF8String ?: "no error");
        return 1;
    }
    float px[W * W * 4]; [rt getBytes:px bytesPerRow:W * 16 fromRegion:MTLRegionMake2D(0, 0, W, W) mipmapLevel:0];
    int bad = 0;
    for (int i = 0; i < W * W; i++)   // NaN fails: no comparison with it is true
        if (!(isfinite(px[4 * i]) && fabsf(px[4 * i] - want) <= 2e-3f)) { if (bad++ < 2) printf("  pixel %d got %g want %g\n", i, px[4 * i], want); }
    printf("%s: %s (got %g, want %g)\n", name, bad ? "WRONG" : "CORRECT", px[0], want);
    return bad != 0;
}
int main(void) { @autoreleasepool {
    d = MTLCreateSystemDefaultDevice(); id<MTLCommandQueue> q = [d newCommandQueue];
    void (*install)(void) = dlsym(RTLD_DEFAULT, "agb_install"); if (install) install(); else printf("libargbuf not loaded\n");
    NSError *e = nil; id<MTLLibrary> lib = [d newLibraryWithSource:src options:nil error:&e];
    if (!lib) { printf("library FAILED %s\n", e.localizedDescription.UTF8String); return 1; }
    MTLTextureDescriptor *td = [MTLTextureDescriptor texture2DDescriptorWithPixelFormat:MTLPixelFormatRGBA32Float width:2 height:1 mipmapped:NO];
    id<MTLTexture> tex = [d newTextureWithDescriptor:td];
    float px[8] = { 0, 0, 0, 0, 1, 1, 1, 1 };
    [tex replaceRegion:MTLRegionMake2D(0, 0, 2, 1) mipmapLevel:0 withBytes:px bytesPerRow:32];
    id<MTLSamplerState> lin = sampler(YES), near = sampler(NO);
    id<MTLRenderPipelineState> pi = pipeline(lib, @"plain", @"implicit"), pl = pipeline(lib, @"plain", @"level0"),
                               pv = pipeline(lib, @"vsample", @"passed"), p2 = pipeline(lib, @"plain", @"two");
    if (!pi || !pl || !pv || !p2) return 2;
    id<MTLFunction> fi = [lib newFunctionWithName:@"implicit"], fv = [lib newFunctionWithName:@"vsample"], f2 = [lib newFunctionWithName:@"two"];
    int fails = 0;
    for (int which = 0; which < 2; which++) {
        id<MTLSamplerState> s = which ? near : lin; float want = which ? 1 : 0.75f;
        const char *kind = which ? "nearest" : "linear";
        char name[96];
        id<MTLBuffer> a = ab(fi, 0, tex, s);
        snprintf(name, sizeof name, "fragment, implicit LOD (%s)", kind);
        fails += draw(name, q, pi, ^(id<MTLRenderCommandEncoder> re) { [re setFragmentBuffer:a offset:0 atIndex:0]; }, want);
        snprintf(name, sizeof name, "fragment, level(0) (%s)", kind);
        fails += draw(name, q, pl, ^(id<MTLRenderCommandEncoder> re) { [re setFragmentBuffer:a offset:0 atIndex:0]; }, want);
        id<MTLBuffer> va = ab(fv, 0, tex, s);
        snprintf(name, sizeof name, "vertex, level(0) (%s)", kind);
        fails += draw(name, q, pv, ^(id<MTLRenderCommandEncoder> re) { [re setVertexBuffer:va offset:0 atIndex:0]; }, want);
    }
    // controls without argument buffers: the function's own texture (slot 0) and sampler at slot N
    for (int n = 0; n < 4; n++) {
        static const int slot[4] = { 0, 9, 10, 15 };
        id<MTLRenderPipelineState> po = pipeline(lib, @"plain", [NSString stringWithFormat:@"own%d", slot[n]]); if (!po) return 2;
        char name[96]; snprintf(name, sizeof name, "fragment, own sampler at slot %d (linear)", slot[n]);
        fails += draw(name, q, po, ^(id<MTLRenderCommandEncoder> re) { [re setFragmentTexture:tex atIndex:0]; [re setFragmentSamplerState:lin atIndex:slot[n]]; }, 0.75f);
    }
    {   // an argument-buffer texture sampled with the function's own sampler
        id<MTLRenderPipelineState> po = pipeline(lib, @"plain", @"abtexown"); if (!po) return 2;
        id<MTLArgumentEncoder> enc = [[lib newFunctionWithName:@"abtexown"] newArgumentEncoderWithBufferIndex:0];
        id<MTLBuffer> at = [d newBufferWithLength:64 options:MTLResourceStorageModeShared];
        [enc setArgumentBuffer:at offset:0]; [enc setTexture:tex atIndex:0];
        fails += draw("fragment, argument-buffer texture, own sampler (linear)", q, po, ^(id<MTLRenderCommandEncoder> re) {
            [re setFragmentBuffer:at offset:0 atIndex:0]; [re setFragmentSamplerState:lin atIndex:3]; }, 0.75f);
    }
    id<MTLBuffer> a = ab(f2, 0, tex, near), b = ab(f2, 1, tex, lin);
    fails += draw("fragment, two argument buffers, different samplers", q, p2, ^(id<MTLRenderCommandEncoder> re) {
        [re setFragmentBuffer:a offset:0 atIndex:0]; [re setFragmentBuffer:b offset:0 atIndex:1]; }, 1 + 100 * 0.75f);
    // the function's own texture (slot 0) sampled with an argument-buffer sampler: the linear sampler has handle 0 and
    // the nearest one handle 1 (first encoded above), so both ends of the texture's SAMPLER_NUM list are used
    id<MTLRenderPipelineState> pot = pipeline(lib, @"plain", @"owntex"), pvt = pipeline(lib, @"vowntex", @"passed"),
                               pob = pipeline(lib, @"plain", @"ownboth");
    if (!pot || !pvt || !pob) return 2;
    id<MTLFunction> fot = [lib newFunctionWithName:@"owntex"], fvt = [lib newFunctionWithName:@"vowntex"], fob = [lib newFunctionWithName:@"ownboth"];
    for (int which = 0; which < 2; which++) {
        id<MTLSamplerState> s = which ? near : lin; float want = which ? 1 : 0.75f;
        const char *kind = which ? "nearest" : "linear";
        char name[128]; uint32_t h = 0;
        id<MTLBuffer> fa = absampler(fot, s, &h);
        snprintf(name, sizeof name, "fragment, own texture, argument-buffer sampler (%s, handle %u)", kind, h);
        fails += draw(name, q, pot, ^(id<MTLRenderCommandEncoder> re) { [re setFragmentTexture:tex atIndex:0]; [re setFragmentBuffer:fa offset:0 atIndex:0]; }, want);
        id<MTLBuffer> va = absampler(fvt, s, &h);
        snprintf(name, sizeof name, "vertex, own texture, argument-buffer sampler, level(0) (%s, handle %u)", kind, h);
        fails += draw(name, q, pvt, ^(id<MTLRenderCommandEncoder> re) { [re setVertexTexture:tex atIndex:0]; [re setVertexBuffer:va offset:0 atIndex:0]; }, want);
        id<MTLBuffer> ba = absampler(fob, s, &h);
        snprintf(name, sizeof name, "fragment, own texture, own sampler (linear) + argument-buffer sampler (%s, handle %u)", kind, h);
        fails += draw(name, q, pob, ^(id<MTLRenderCommandEncoder> re) {
            [re setFragmentTexture:tex atIndex:0]; [re setFragmentSamplerState:lin atIndex:2]; [re setFragmentBuffer:ba offset:0 atIndex:0]; }, 0.75f + 100 * want);
    }
    printf("%s\n", fails ? "FAILURES" : "ALL CORRECT");
    return fails ? 3 : 0;
} }
