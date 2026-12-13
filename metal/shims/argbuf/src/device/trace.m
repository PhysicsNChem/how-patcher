// trace.m: AGB_TRACE_FRAMES=DELAY,COUNT (diagnosis; off by default and nothing here is installed without it).
//
// The render work of COUNT command buffers, the first ones that open a render pass DELAY seconds or more after
// libargbuf installs, is written to NSTemporaryDirectory()/agb-frames-PID.txt (the path is logged once): every render
// pass (attachments, load and store actions, clear values), every encoder state change in the order the app made it
// (pipeline with its functions, blend and formats; depth/stencil state; cull, winding, fill, depth clip; viewport,
// scissor; buffers with the first bytes at their offset; bytes; textures; samplers), the argument buffers each draw
// binds (layout slots, the value in memory at each slot, the resource recorded for it) and each draw with its first
// four arguments. Textures say which ASTC format the app asked for. Resources are named by address, so lines from
// different calls can be matched.
// When a traced command buffer commits, the color attachments of its render passes (single-sample, not
// framebufferOnly) are copied out and written beside the trace as agb-frames-PID-C<n>-<texture>-<w>x<h>-f<format>.raw
// (rows of raw texels, as the texture holds them): what the passes left in them.
// AGB_TRACE_SKIP=TEXT (with AGB_TRACE_FRAMES): in traced command buffers, draws whose pipeline description contains
// TEXT are not made (logged as skipped), to see what the other draws leave.
// AGB_TRACE_SOLID=TEXT: in traced command buffers, a pipeline whose description contains TEXT is replaced by a copy
// whose fragment function returns opaque magenta, without blending: where its draws cover pixels shows whether
// they rasterize at all, whatever their own fragment function computes.
// AGB_TRACE_SOLID_SRC=MSL: the replacement fragment function is agb_trace_fragment from this Metal source instead
// (to look at what the vertex stage hands on, e.g. a [[stage_in]] struct with the same member names and types).
// AGB_TRACE_DEPTH=always: in traced command buffers, every depth/stencil state is replaced by one that tests nothing.
// AGB_TRACE_READ=TEXT: textures bound in traced command buffers whose label contains TEXT are read back too.
// AGB_TRACE_WHITE=TEXT: in traced command buffers, textures whose label contains TEXT are bound as an opaque white
// 4x4 RGBA8 texture instead (the binding the app asked for is logged first).
#import <Foundation/Foundation.h>
#import <Metal/Metal.h>
#import <objc/runtime.h>
#import <os/lock.h>
#import <stdatomic.h>
#import <unistd.h>
#import <pthread.h>

void agb_trace_install(Class dev, Class cb, Class rce, void (*log)(const char *, ...));
NSString *agb_trace_encoder(id enc);
void agb_trace_write(NSString *tag, NSString *line);
NSString *agb_trace_res(id r);
NSString *agb_trace_hex(const void *p, NSUInteger n);
NSUInteger agb_astc_app_format(id tex);
BOOL g_agb_trace;

static FILE *g_out;
static os_unfair_lock g_outLock = OS_UNFAIR_LOCK_INIT;
static CFAbsoluteTime g_t0, g_start;
static _Atomic int g_left, g_cbSeq;
static char cbKey, encKey, encSeqKey, passTexKey, pipeKey, encCbKey;
static const char *g_skip, *g_solid, *g_read, *g_white;
static id g_whiteTex;
static BOOL g_depthAlways;
static NSMapTable *g_pipeDescs, *g_solids;   // pipeline -> its descriptor (copy); pipeline -> magenta variant
static id g_dssAlways; static id<MTLFunction> g_magenta;
static NSMapTable *g_pipes, *g_dss, *g_samps;   // object (opaque pointer) -> description
static os_unfair_lock g_mapLock = OS_UNFAIR_LOCK_INIT;

void agb_trace_write(NSString *tag, NSString *line) {
    if (!g_out) return;
    os_unfair_lock_lock(&g_outLock);
    fprintf(g_out, "%9.3f %s %s\n", (CFAbsoluteTimeGetCurrent() - g_t0) * 1000.0, tag.UTF8String, line.UTF8String);
    fflush(g_out);
    os_unfair_lock_unlock(&g_outLock);
}

NSString *agb_trace_hex(const void *p, NSUInteger n) {
    if (!p) return @"(no CPU contents)";
    NSMutableString *s = [NSMutableString stringWithCapacity:n * 3];
    const uint8_t *b = p;
    for (NSUInteger i = 0; i < n; i++) [s appendFormat:i && i % 4 == 0 ? @" %02x" : @"%02x", b[i]];
    return s;
}

static NSString *mapGet(NSMapTable *m, id k) {
    os_unfair_lock_lock(&g_mapLock); NSString *s = [m objectForKey:k]; os_unfair_lock_unlock(&g_mapLock);
    return s;
}
static void mapSet(NSMapTable *m, id k, NSString *v) {
    if (!k || !v) return;
    os_unfair_lock_lock(&g_mapLock); [m setObject:v forKey:k]; os_unfair_lock_unlock(&g_mapLock);
}

NSString *agb_trace_res(id r) {
    if (!r) return @"nil";
    if ([r respondsToSelector:@selector(pixelFormat)] && [r respondsToSelector:@selector(mipmapLevelCount)]) {
        id<MTLTexture> t = r; NSUInteger astc = agb_astc_app_format(t);
        return [NSString stringWithFormat:@"tex %p %lux%lux%lu fmt %lu%@ type %lu mips %lu arr %lu samples %lu usage 0x%lx storage %lu%@%@",
            t, (unsigned long)t.width, (unsigned long)t.height, (unsigned long)t.depth, (unsigned long)t.pixelFormat,
            astc ? [NSString stringWithFormat:@" (app: astc %lu)", (unsigned long)astc] : @"", (unsigned long)t.textureType,
            (unsigned long)t.mipmapLevelCount, (unsigned long)t.arrayLength, (unsigned long)t.sampleCount, (unsigned long)t.usage,
            (unsigned long)t.storageMode, t.isFramebufferOnly ? @" framebufferOnly" : @"", t.label.length ? [NSString stringWithFormat:@" '%@'", t.label] : @""];
    }
    if ([r respondsToSelector:@selector(contents)] && [r respondsToSelector:@selector(length)]) {
        id<MTLBuffer> b = r;
        return [NSString stringWithFormat:@"buf %p len %lu storage %lu%@", b, (unsigned long)b.length, (unsigned long)b.storageMode,
            b.label.length ? [NSString stringWithFormat:@" '%@'", b.label] : @""];
    }
    NSString *s = mapGet(g_samps, r);
    if (s) return [NSString stringWithFormat:@"samp %p %@", r, s];
    return [NSString stringWithFormat:@"%s %p", object_getClassName(r), r];
}

// ---- descriptions recorded when objects are made ---------------------------------------------------------------
static NSString *pipeDesc(MTLRenderPipelineDescriptor *pd) {
    NSMutableString *s = [NSMutableString stringWithFormat:@"'%@' vertex %@ fragment %@", pd.label ?: @"",
                          pd.vertexFunction.name ?: @"-", pd.fragmentFunction.name ?: @"-"];
    for (NSUInteger i = 0; i < 8; i++) {
        MTLRenderPipelineColorAttachmentDescriptor *c = pd.colorAttachments[i];
        if (!c.pixelFormat) continue;
        [s appendFormat:@" c%lu fmt %lu mask %lx", (unsigned long)i, (unsigned long)c.pixelFormat, (unsigned long)c.writeMask];
        if (c.blendingEnabled)
            [s appendFormat:@" blend rgb op %lu src %lu dst %lu, alpha op %lu src %lu dst %lu", (unsigned long)c.rgbBlendOperation,
             (unsigned long)c.sourceRGBBlendFactor, (unsigned long)c.destinationRGBBlendFactor, (unsigned long)c.alphaBlendOperation,
             (unsigned long)c.sourceAlphaBlendFactor, (unsigned long)c.destinationAlphaBlendFactor];
        else [s appendString:@" no blend"];
    }
    [s appendFormat:@" depth %lu stencil %lu samples %lu alphaToCoverage %d rasterization %d topology %lu",
     (unsigned long)pd.depthAttachmentPixelFormat, (unsigned long)pd.stencilAttachmentPixelFormat, (unsigned long)pd.rasterSampleCount,
     pd.alphaToCoverageEnabled, pd.rasterizationEnabled, (unsigned long)pd.inputPrimitiveTopology];
    return s;
}
static NSString *stencilDesc(MTLStencilDescriptor *d) {
    return [NSString stringWithFormat:@"cmp %lu fail %lu depthFail %lu pass %lu read %x write %x", (unsigned long)d.stencilCompareFunction,
            (unsigned long)d.stencilFailureOperation, (unsigned long)d.depthFailureOperation, (unsigned long)d.depthStencilPassOperation,
            d.readMask, d.writeMask];
}
static NSString *dssDesc(MTLDepthStencilDescriptor *d) {
    return [NSString stringWithFormat:@"'%@' depth cmp %lu write %d, front %@, back %@", d.label ?: @"", (unsigned long)d.depthCompareFunction,
            d.depthWriteEnabled, stencilDesc(d.frontFaceStencil), stencilDesc(d.backFaceStencil)];
}
static NSString *sampDesc(MTLSamplerDescriptor *d) {
    return [NSString stringWithFormat:@"'%@' min %lu mag %lu mip %lu address %lu %lu %lu compare %lu lod %.2f..%.2f aniso %lu normalized %d argbuf %d",
            d.label ?: @"", (unsigned long)d.minFilter, (unsigned long)d.magFilter, (unsigned long)d.mipFilter, (unsigned long)d.sAddressMode,
            (unsigned long)d.tAddressMode, (unsigned long)d.rAddressMode, (unsigned long)d.compareFunction, d.lodMinClamp, d.lodMaxClamp,
            (unsigned long)d.maxAnisotropy, d.normalizedCoordinates, d.supportArgumentBuffers];
}

// ---- which command buffers and encoders are traced -------------------------------------------------------------
static int cbTraced(id cb, BOOL start) {
    NSNumber *n = objc_getAssociatedObject(cb, &cbKey);
    if (n || !start) return n.intValue;
    if (atomic_load(&g_left) <= 0 || CFAbsoluteTimeGetCurrent() < g_start) return 0;
    if (atomic_fetch_sub(&g_left, 1) <= 0) return 0;
    int k = atomic_fetch_add(&g_cbSeq, 1) + 1;
    objc_setAssociatedObject(cb, &cbKey, @(k), OBJC_ASSOCIATION_RETAIN_NONATOMIC);
    uint64_t tid = 0; pthread_threadid_np(NULL, &tid);
    agb_trace_write([NSString stringWithFormat:@"C%d", k], [NSString stringWithFormat:@"command buffer %p '%@' thread %llu", cb,
                     [(id<MTLCommandBuffer>)cb label] ?: @"", tid]);
    return k;
}
NSString *agb_trace_encoder(id enc) { return enc ? objc_getAssociatedObject(enc, &encKey) : nil; }
static NSString *tagEncoder(id enc, id cb, const char *kind) {
    int c = cbTraced(cb, NO); if (!c || !enc) return nil;
    int e = [objc_getAssociatedObject(cb, &encSeqKey) intValue] + 1;
    objc_setAssociatedObject(cb, &encSeqKey, @(e), OBJC_ASSOCIATION_RETAIN_NONATOMIC);
    NSString *tag = [NSString stringWithFormat:@"C%d.E%d", c, e];
    objc_setAssociatedObject(enc, &encKey, tag, OBJC_ASSOCIATION_RETAIN_NONATOMIC);
    objc_setAssociatedObject(enc, &encCbKey, cb, OBJC_ASSOCIATION_ASSIGN);   // the command buffer outlives its encoders
    agb_trace_write(tag, [NSString stringWithFormat:@"%s encoder %p", kind, enc]);
    return tag;
}

static NSString *attDesc(MTLRenderPassAttachmentDescriptor *a) {
    NSMutableString *s = [NSMutableString stringWithFormat:@"%@ level %lu slice %lu depthPlane %lu load %lu store %lu", agb_trace_res(a.texture),
                          (unsigned long)a.level, (unsigned long)a.slice, (unsigned long)a.depthPlane, (unsigned long)a.loadAction, (unsigned long)a.storeAction];
    if (a.resolveTexture) [s appendFormat:@" resolve %@", agb_trace_res(a.resolveTexture)];
    return s;
}
static void passDesc(NSString *tag, MTLRenderPassDescriptor *rp) {
    for (NSUInteger i = 0; i < 8; i++) {
        MTLRenderPassColorAttachmentDescriptor *c = rp.colorAttachments[i]; if (!c.texture) continue;
        MTLClearColor k = c.clearColor;
        agb_trace_write(tag, [NSString stringWithFormat:@"pass color%lu %@ clear %.4f %.4f %.4f %.4f", (unsigned long)i, attDesc(c), k.red, k.green, k.blue, k.alpha]);
    }
    if (rp.depthAttachment.texture) agb_trace_write(tag, [NSString stringWithFormat:@"pass depth %@ clear %.5f", attDesc(rp.depthAttachment), rp.depthAttachment.clearDepth]);
    if (rp.stencilAttachment.texture) agb_trace_write(tag, [NSString stringWithFormat:@"pass stencil %@ clear %u", attDesc(rp.stencilAttachment), rp.stencilAttachment.clearStencil]);
    NSUInteger w = [rp respondsToSelector:@selector(renderTargetWidth)] ? rp.renderTargetWidth : 0, h = [rp respondsToSelector:@selector(renderTargetHeight)] ? rp.renderTargetHeight : 0;
    agb_trace_write(tag, [NSString stringWithFormat:@"pass target %lux%lu visibility %@", (unsigned long)w, (unsigned long)h, rp.visibilityResultBuffer ? agb_trace_res(rp.visibilityResultBuffer) : @"nil"]);
}

// ---- hooks -------------------------------------------------------------------------------------------------------
static IMP trace_replace(Class c, SEL sel, id block) {
    Method m = class_getInstanceMethod(c, sel);
    if (!m) return NULL;
    IMP imp = imp_implementationWithBlock(block), orig = method_getImplementation(m);
    if (!class_addMethod(c, sel, imp, method_getTypeEncoding(m))) method_setImplementation(class_getInstanceMethod(c, sel), imp);
    return orig;
}
#define T(enc) NSString *tag_ = agb_trace_encoder(enc); if (tag_)
#define W(...) agb_trace_write(tag_, [NSString stringWithFormat:__VA_ARGS__])

static void keepDesc(id p, MTLRenderPipelineDescriptor *pd) {
    if (!g_solid) return;
    os_unfair_lock_lock(&g_mapLock); [g_pipeDescs setObject:[pd copy] forKey:p]; os_unfair_lock_unlock(&g_mapLock);
}
// the magenta variant of pipeline P (made once), or nil
static id solidVariant(id enc, id p, NSString *desc) {
    if (!g_solid || !p || ![desc containsString:@(g_solid)]) return nil;
    os_unfair_lock_lock(&g_mapLock);
    id v = [g_solids objectForKey:p]; MTLRenderPipelineDescriptor *pd = [g_pipeDescs objectForKey:p];
    os_unfair_lock_unlock(&g_mapLock);
    if (v) return v;
    if (!pd) { agb_trace_write(agb_trace_encoder(enc), [NSString stringWithFormat:@"solid: no descriptor kept for %p", p]); return nil; }
    id<MTLDevice> dev = [(id<MTLRenderCommandEncoder>)enc device];
    @synchronized (g_solids) {
        if (!g_magenta) {
            NSError *e = nil; const char *src = getenv("AGB_TRACE_SOLID_SRC");
            id<MTLLibrary> lib = [dev newLibraryWithSource:src ? @(src) : @"#include <metal_stdlib>\nusing namespace metal;\n"
                                  "fragment float4 agb_trace_fragment() { return float4(1.0, 0.0, 1.0, 1.0); }\n" options:nil error:&e];
            g_magenta = [lib newFunctionWithName:@"agb_trace_fragment"];
            if (!g_magenta) agb_trace_write(agb_trace_encoder(enc), [NSString stringWithFormat:@"solid: library failed: %@", e.localizedDescription]);
        }
    }
    if (!g_magenta) return nil;
    MTLRenderPipelineDescriptor *c = [pd copy];
    c.fragmentFunction = g_magenta; c.label = [@"agb-solid " stringByAppendingString:pd.label ?: @""];
    for (NSUInteger i = 0; i < 8; i++) c.colorAttachments[i].blendingEnabled = NO;
    NSError *e = nil;
    v = [dev newRenderPipelineStateWithDescriptor:c error:&e];
    agb_trace_write(agb_trace_encoder(enc), [NSString stringWithFormat:@"solid: variant of %p -> %p%@", p, v, v ? @"" : [@" failed: " stringByAppendingString:e.localizedDescription ?: @"?"]]);
    if (v) { os_unfair_lock_lock(&g_mapLock); [g_solids setObject:v forKey:p]; os_unfair_lock_unlock(&g_mapLock); }
    return v;
}
static id depthAlways(id enc) {
    @synchronized (g_pipes) {
        if (!g_dssAlways) {
            MTLDepthStencilDescriptor *d = [MTLDepthStencilDescriptor new]; d.depthCompareFunction = MTLCompareFunctionAlways; d.depthWriteEnabled = NO;
            g_dssAlways = [[(id<MTLRenderCommandEncoder>)enc device] newDepthStencilStateWithDescriptor:d];
        }
        return g_dssAlways;
    }
}

static void hookDevice(Class dev) {
    { SEL s = @selector(newRenderPipelineStateWithDescriptor:error:); __block IMP o = NULL;
      o = trace_replace(dev, s, ^id(id d, MTLRenderPipelineDescriptor *pd, NSError **e) __attribute__((ns_returns_retained)) {
          id p = ((id (*)(id, SEL, id, NSError **))o)(d, s, pd, e); if (p && pd) { mapSet(g_pipes, p, pipeDesc(pd)); keepDesc(p, pd); } return p; }); }
    { SEL s = @selector(newRenderPipelineStateWithDescriptor:options:reflection:error:); __block IMP o = NULL;
      o = trace_replace(dev, s, ^id(id d, MTLRenderPipelineDescriptor *pd, MTLPipelineOption opt, id *refl, NSError **e) __attribute__((ns_returns_retained)) {
          id p = ((id (*)(id, SEL, id, MTLPipelineOption, id *, NSError **))o)(d, s, pd, opt, refl, e); if (p && pd) { mapSet(g_pipes, p, pipeDesc(pd)); keepDesc(p, pd); } return p; }); }
    { SEL s = @selector(newRenderPipelineStateWithDescriptor:completionHandler:); __block IMP o = NULL;
      o = trace_replace(dev, s, ^void(id d, MTLRenderPipelineDescriptor *pd, void (^cb)(id, NSError *)) {
          NSString *desc = pd ? pipeDesc(pd) : nil;
          MTLRenderPipelineDescriptor *keep = g_solid && pd ? [pd copy] : nil;
          ((void (*)(id, SEL, id, id))o)(d, s, pd, ^(id p, NSError *e) { if (p) { mapSet(g_pipes, p, desc); if (keep) keepDesc(p, keep); } if (cb) cb(p, e); }); }); }
    { SEL s = @selector(newRenderPipelineStateWithDescriptor:options:completionHandler:); __block IMP o = NULL;
      o = trace_replace(dev, s, ^void(id d, MTLRenderPipelineDescriptor *pd, MTLPipelineOption opt, void (^cb)(id, id, NSError *)) {
          NSString *desc = pd ? pipeDesc(pd) : nil;
          MTLRenderPipelineDescriptor *keep = g_solid && pd ? [pd copy] : nil;
          ((void (*)(id, SEL, id, MTLPipelineOption, id))o)(d, s, pd, opt, ^(id p, id refl, NSError *e) { if (p) { mapSet(g_pipes, p, desc); if (keep) keepDesc(p, keep); } if (cb) cb(p, refl, e); }); }); }
    { SEL s = @selector(newDepthStencilStateWithDescriptor:); __block IMP o = NULL;
      o = trace_replace(dev, s, ^id(id d, MTLDepthStencilDescriptor *dd) __attribute__((ns_returns_retained)) {
          id x = ((id (*)(id, SEL, id))o)(d, s, dd); if (x && dd) mapSet(g_dss, x, dssDesc(dd)); return x; }); }
    { SEL s = @selector(newSamplerStateWithDescriptor:); __block IMP o = NULL;
      o = trace_replace(dev, s, ^id(id d, MTLSamplerDescriptor *sd) __attribute__((ns_returns_retained)) {
          id x = ((id (*)(id, SEL, id))o)(d, s, sd); if (x && sd) mapSet(g_samps, x, sampDesc(sd)); return x; }); }
}

// bytes per texel of the formats read back (0: not read back)
static NSUInteger texelBytes(MTLPixelFormat f) {
    switch (f) {
    case MTLPixelFormatR8Unorm: case MTLPixelFormatR8Unorm_sRGB: case MTLPixelFormatA8Unorm: return 1;
    case MTLPixelFormatRG8Unorm: case MTLPixelFormatR16Float: case MTLPixelFormatR16Unorm: return 2;
    case MTLPixelFormatRGBA8Unorm: case MTLPixelFormatRGBA8Unorm_sRGB: case MTLPixelFormatBGRA8Unorm: case MTLPixelFormatBGRA8Unorm_sRGB:
    case MTLPixelFormatRGB10A2Unorm: case MTLPixelFormatBGR10A2Unorm: case MTLPixelFormatRG11B10Float: case MTLPixelFormatRGB9E5Float:
    case MTLPixelFormatR32Float: case MTLPixelFormatRG16Float: case MTLPixelFormatRG16Unorm: return 4;
    case MTLPixelFormatRGBA16Float: case MTLPixelFormatRGBA16Unorm: case MTLPixelFormatRG32Float: return 8;
    case MTLPixelFormatRGBA32Float: return 16;
    default: return 0;
    }
}
// copy the traced passes' color attachments into shared buffers at the end of the command buffer; write them when done
static void readBack(id<MTLCommandBuffer> cb, int c) {
    NSArray<id<MTLTexture>> *texs = objc_getAssociatedObject(cb, &passTexKey);
    if (!texs.count) return;
    NSMutableArray *pairs = [NSMutableArray new];
    id<MTLBlitCommandEncoder> be = nil;
    for (id<MTLTexture> t in texs) {
        NSUInteger bpp = texelBytes(t.pixelFormat), row = t.width * bpp, len = row * t.height;
        if (!bpp || !len || t.textureType != MTLTextureType2D) continue;
        id<MTLBuffer> b = [t.device newBufferWithLength:len options:MTLResourceStorageModeShared];
        if (!b) continue;
        if (!be) be = [cb blitCommandEncoder];
        [be copyFromTexture:t sourceSlice:0 sourceLevel:0 sourceOrigin:MTLOriginMake(0, 0, 0) sourceSize:MTLSizeMake(t.width, t.height, 1)
                   toBuffer:b destinationOffset:0 destinationBytesPerRow:row destinationBytesPerImage:len];
        [pairs addObject:@[t, b]];
    }
    [be endEncoding];
    if (!pairs.count) return;
    NSString *dir = NSTemporaryDirectory();
    [cb addCompletedHandler:^(id<MTLCommandBuffer> done) {
        for (NSArray *p in pairs) {
            id<MTLTexture> t = p[0]; id<MTLBuffer> b = p[1];
            NSString *f = [dir stringByAppendingPathComponent:[NSString stringWithFormat:@"agb-frames-%d-C%d-%p-%lux%lu-f%lu.raw", getpid(), c, t,
                           (unsigned long)t.width, (unsigned long)t.height, (unsigned long)t.pixelFormat]];
            BOOL ok = [[NSData dataWithBytesNoCopy:b.contents length:b.length freeWhenDone:NO] writeToFile:f atomically:NO];
            agb_trace_write([NSString stringWithFormat:@"C%d", c], [NSString stringWithFormat:@"read back %@ -> %@%@ (status %ld)", agb_trace_res(t),
                             f.lastPathComponent, ok ? @"" : @" FAILED", (long)done.status]);
        }
    }];
}

BOOL agb_trace_skip(id enc);   // argbuf.m: the draw is not made
BOOL agb_trace_skip(id enc) {
    if (!g_skip) return NO;
    NSString *tag = agb_trace_encoder(enc), *pipe = tag ? objc_getAssociatedObject(enc, &pipeKey) : nil;
    if (!pipe || ![pipe containsString:@(g_skip)]) return NO;
    agb_trace_write(tag, @"skipped (AGB_TRACE_SKIP)");
    return YES;
}

static void hookCommandBuffer(Class cbc) {
    { SEL s = @selector(renderCommandEncoderWithDescriptor:); __block IMP o = NULL;
      o = trace_replace(cbc, s, ^id(id cb, MTLRenderPassDescriptor *rp) {
          BOOL on = cbTraced(cb, YES) != 0;
          id enc = ((id (*)(id, SEL, id))o)(cb, s, rp);
          NSString *tag = on ? tagEncoder(enc, cb, "render") : nil;
          if (tag && rp) {
              passDesc(tag, rp);
              NSMutableArray *list = objc_getAssociatedObject(cb, &passTexKey);
              if (!list) { list = [NSMutableArray new]; objc_setAssociatedObject(cb, &passTexKey, list, OBJC_ASSOCIATION_RETAIN_NONATOMIC); }
              for (NSUInteger i = 0; i < 8; i++) {
                  id<MTLTexture> t = rp.colorAttachments[i].texture;
                  if (t && t.sampleCount == 1 && !t.isFramebufferOnly && ![list containsObject:t]) [list addObject:t];
              }
          }
          return enc; }); }
    { SEL s = @selector(blitCommandEncoder); __block IMP o = NULL;
      o = trace_replace(cbc, s, ^id(id cb) { id enc = ((id (*)(id, SEL))o)(cb, s); tagEncoder(enc, cb, "blit"); return enc; }); }
    { SEL s = @selector(computeCommandEncoder); __block IMP o = NULL;
      o = trace_replace(cbc, s, ^id(id cb) { id enc = ((id (*)(id, SEL))o)(cb, s); tagEncoder(enc, cb, "compute"); return enc; }); }
    { SEL s = @selector(commit); __block IMP o = NULL;
      o = trace_replace(cbc, s, ^void(id cb) {
          int c = cbTraced(cb, NO);
          if (c) { readBack(cb, c); agb_trace_write([NSString stringWithFormat:@"C%d", c], @"commit"); }
          ((void (*)(id, SEL))o)(cb, s); }); }
}

// AGB_TRACE_READ / AGB_TRACE_WHITE for a texture bound in a traced encoder; returns the texture to bind
static id traceTexture(id enc, id<MTLTexture> t) {
    NSString *label = [t respondsToSelector:@selector(label)] ? t.label : nil;
    if (!label.length) return t;
    if (g_read && [label containsString:@(g_read)]) {
        id cb = objc_getAssociatedObject(enc, &encCbKey);
        NSMutableArray *list = cb ? objc_getAssociatedObject(cb, &passTexKey) : nil;
        if (list && ![list containsObject:t]) [list addObject:t];
    }
    if (g_white && [label containsString:@(g_white)]) {
        @synchronized (g_pipes) {
            if (!g_whiteTex) {
                MTLTextureDescriptor *d = [MTLTextureDescriptor texture2DDescriptorWithPixelFormat:MTLPixelFormatRGBA8Unorm width:4 height:4 mipmapped:NO];
                d.usage = MTLTextureUsageShaderRead; d.storageMode = MTLStorageModeManaged;
                id<MTLTexture> w = [t.device newTextureWithDescriptor:d]; uint32_t px[16]; for (int k = 0; k < 16; k++) px[k] = 0xffffffffu;
                [w replaceRegion:MTLRegionMake2D(0, 0, 4, 4) mipmapLevel:0 withBytes:px bytesPerRow:16]; w.label = @"agb-trace-white";
                g_whiteTex = w;
            }
        }
        agb_trace_write(agb_trace_encoder(enc), [NSString stringWithFormat:@"  -> bound as %@ (AGB_TRACE_WHITE)", agb_trace_res(g_whiteTex)]);
        return g_whiteTex;
    }
    return t;
}

static void hookStage(Class rce, NSString *stage, char p) {
    { SEL s = NSSelectorFromString([NSString stringWithFormat:@"set%@Texture:atIndex:", stage]); __block IMP o = NULL;
      o = trace_replace(rce, s, ^void(id enc, id t, NSUInteger i) {
          T(enc) { W(@"%ctex[%lu] %@", p, (unsigned long)i, agb_trace_res(t)); t = traceTexture(enc, t); }
          ((void (*)(id, SEL, id, NSUInteger))o)(enc, s, t, i); }); }
    { SEL s = NSSelectorFromString([NSString stringWithFormat:@"set%@SamplerState:atIndex:", stage]); __block IMP o = NULL;
      o = trace_replace(rce, s, ^void(id enc, id x, NSUInteger i) {
          T(enc) W(@"%csamp[%lu] %@", p, (unsigned long)i, agb_trace_res(x));
          ((void (*)(id, SEL, id, NSUInteger))o)(enc, s, x, i); }); }
    { SEL s = NSSelectorFromString([NSString stringWithFormat:@"set%@Buffer:offset:atIndex:", stage]); __block IMP o = NULL;
      o = trace_replace(rce, s, ^void(id enc, id<MTLBuffer> b, NSUInteger off, NSUInteger i) {
          T(enc) { const uint8_t *c = b ? (const uint8_t *)b.contents : NULL; NSUInteger n = b && off < b.length ? MIN((NSUInteger)64, b.length - off) : 0;
                   W(@"%cbuf[%lu] %@ +%lu: %@", p, (unsigned long)i, agb_trace_res(b), (unsigned long)off, c ? agb_trace_hex(c + off, n) : @"(no CPU contents)"); }
          ((void (*)(id, SEL, id, NSUInteger, NSUInteger))o)(enc, s, b, off, i); }); }
    { SEL s = NSSelectorFromString([NSString stringWithFormat:@"set%@BufferOffset:atIndex:", stage]); __block IMP o = NULL;
      o = trace_replace(rce, s, ^void(id enc, NSUInteger off, NSUInteger i) { T(enc) W(@"%cbufoffset[%lu] +%lu", p, (unsigned long)i, (unsigned long)off); ((void (*)(id, SEL, NSUInteger, NSUInteger))o)(enc, s, off, i); }); }
    { SEL s = NSSelectorFromString([NSString stringWithFormat:@"set%@Bytes:length:atIndex:", stage]); __block IMP o = NULL;
      o = trace_replace(rce, s, ^void(id enc, const void *b, NSUInteger n, NSUInteger i) { T(enc) W(@"%cbytes[%lu] len %lu: %@", p, (unsigned long)i, (unsigned long)n, agb_trace_hex(b, MIN(n, (NSUInteger)128))); ((void (*)(id, SEL, const void *, NSUInteger, NSUInteger))o)(enc, s, b, n, i); }); }
}

static void hookRender(Class rce) {
    hookStage(rce, @"Vertex", 'v');
    hookStage(rce, @"Fragment", 'f');
    { SEL s = @selector(setRenderPipelineState:); __block IMP o = NULL;
      o = trace_replace(rce, s, ^void(id enc, id x) {
          T(enc) { NSString *d = mapGet(g_pipes, x) ?: @"(made before tracing)"; W(@"pipeline %p %@", x, d);
                   objc_setAssociatedObject(enc, &pipeKey, d, OBJC_ASSOCIATION_RETAIN_NONATOMIC);
                   id v = solidVariant(enc, x, d); if (v) { W(@"pipeline replaced by its magenta variant %p (AGB_TRACE_SOLID)", v); x = v; } }
          ((void (*)(id, SEL, id))o)(enc, s, x); }); }
    { SEL s = @selector(setDepthStencilState:); __block IMP o = NULL;
      o = trace_replace(rce, s, ^void(id enc, id x) {
          T(enc) { W(@"depthStencil %p %@", x, x ? (mapGet(g_dss, x) ?: @"(made before tracing)") : @"");
                   if (g_depthAlways) { x = depthAlways(enc); W(@"depthStencil replaced by %p: depth always, no write (AGB_TRACE_DEPTH)", x); } }
          ((void (*)(id, SEL, id))o)(enc, s, x); }); }
#define U1(SELNAME, NAME) { SEL s = @selector(SELNAME); __block IMP o = NULL; \
      o = trace_replace(rce, s, ^void(id enc, NSUInteger v) { T(enc) W(@NAME " %lu", (unsigned long)v); ((void (*)(id, SEL, NSUInteger))o)(enc, s, v); }); }
    U1(setCullMode:, "cull") U1(setFrontFacingWinding:, "winding") U1(setTriangleFillMode:, "fill") U1(setDepthClipMode:, "depthClip")
#undef U1
    { SEL s = @selector(setViewport:); __block IMP o = NULL;
      o = trace_replace(rce, s, ^void(id enc, MTLViewport v) { T(enc) W(@"viewport %.1f %.1f %.1f %.1f depth %.3f %.3f", v.originX, v.originY, v.width, v.height, v.znear, v.zfar); ((void (*)(id, SEL, MTLViewport))o)(enc, s, v); }); }
    { SEL s = @selector(setScissorRect:); __block IMP o = NULL;
      o = trace_replace(rce, s, ^void(id enc, MTLScissorRect r) { T(enc) W(@"scissor %lu %lu %lu %lu", (unsigned long)r.x, (unsigned long)r.y, (unsigned long)r.width, (unsigned long)r.height); ((void (*)(id, SEL, MTLScissorRect))o)(enc, s, r); }); }
    { SEL s = @selector(setStencilReferenceValue:); __block IMP o = NULL;
      o = trace_replace(rce, s, ^void(id enc, uint32_t v) { T(enc) W(@"stencilRef %u", v); ((void (*)(id, SEL, uint32_t))o)(enc, s, v); }); }
    { SEL s = @selector(setStencilFrontReferenceValue:backReferenceValue:); __block IMP o = NULL;
      o = trace_replace(rce, s, ^void(id enc, uint32_t f, uint32_t b) { T(enc) W(@"stencilRef front %u back %u", f, b); ((void (*)(id, SEL, uint32_t, uint32_t))o)(enc, s, f, b); }); }
    { SEL s = @selector(setBlendColorRed:green:blue:alpha:); __block IMP o = NULL;
      o = trace_replace(rce, s, ^void(id enc, float r, float g, float b, float a) { T(enc) W(@"blendColor %.3f %.3f %.3f %.3f", r, g, b, a); ((void (*)(id, SEL, float, float, float, float))o)(enc, s, r, g, b, a); }); }
    { SEL s = @selector(setDepthBias:slopeScale:clamp:); __block IMP o = NULL;
      o = trace_replace(rce, s, ^void(id enc, float b, float sl, float c) { T(enc) W(@"depthBias %.4f slope %.4f clamp %.4f", b, sl, c); ((void (*)(id, SEL, float, float, float))o)(enc, s, b, sl, c); }); }
    { SEL s = @selector(endEncoding); __block IMP o = NULL;
      o = trace_replace(rce, s, ^void(id enc) { T(enc) W(@"end"); ((void (*)(id, SEL))o)(enc, s); }); }
}

void agb_trace_install(Class dev, Class cb, Class rce, void (*log)(const char *, ...)) {
    const char *v = getenv("AGB_TRACE_FRAMES");
    if (!v || !dev || !cb || !rce) return;
    double delay = 0; int count = 0;
    if (sscanf(v, "%lf,%d", &delay, &count) != 2 || count <= 0) { log("AGB_TRACE_FRAMES=%s: expected DELAY,COUNT", v); return; }
    NSString *path = [NSTemporaryDirectory() stringByAppendingPathComponent:[NSString stringWithFormat:@"agb-frames-%d.txt", getpid()]];
    g_out = fopen(path.fileSystemRepresentation, "w");
    if (!g_out) { log("frame trace: cannot write %s", path.UTF8String); return; }
    NSPointerFunctionsOptions opaque = NSPointerFunctionsOpaqueMemory | NSPointerFunctionsOpaquePersonality;
    g_pipes = [[NSMapTable alloc] initWithKeyOptions:opaque valueOptions:NSPointerFunctionsStrongMemory capacity:256];
    g_dss = [[NSMapTable alloc] initWithKeyOptions:opaque valueOptions:NSPointerFunctionsStrongMemory capacity:64];
    g_samps = [[NSMapTable alloc] initWithKeyOptions:opaque valueOptions:NSPointerFunctionsStrongMemory capacity:64];
    g_t0 = CFAbsoluteTimeGetCurrent(); g_start = g_t0 + delay; atomic_store(&g_left, count);
    const char *skip = getenv("AGB_TRACE_SKIP"); if (skip && *skip) g_skip = strdup(skip);
    const char *solid = getenv("AGB_TRACE_SOLID"); if (solid && *solid) g_solid = strdup(solid);
    const char *rd = getenv("AGB_TRACE_READ"); if (rd && *rd) g_read = strdup(rd);
    const char *wh = getenv("AGB_TRACE_WHITE"); if (wh && *wh) g_white = strdup(wh);
    const char *depth = getenv("AGB_TRACE_DEPTH"); g_depthAlways = depth && !strcmp(depth, "always");
    g_pipeDescs = [[NSMapTable alloc] initWithKeyOptions:opaque valueOptions:NSPointerFunctionsStrongMemory capacity:256];
    g_solids = [[NSMapTable alloc] initWithKeyOptions:opaque valueOptions:NSPointerFunctionsStrongMemory capacity:16];
    hookDevice(dev); hookCommandBuffer(cb); hookRender(rce);
    g_agb_trace = YES;
    log("frame trace: %d command buffers from %.0f s, into %s; skip '%s' solid '%s' depth %s read '%s' white '%s'", count, delay,
        path.UTF8String, g_skip ?: "", g_solid ?: "", g_depthAlways ? "always" : "as asked", g_read ?: "", g_white ?: "");
}
