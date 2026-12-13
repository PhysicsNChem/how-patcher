// astc.m: ASTC textures on the HD 4000 (Gen7 has no ASTC sampler support).
//
// Weather's WeatherMaps loads KTX map textures in ASTC 8x8 (MTLPixelFormatASTC_8x8_LDR) and MetalOld's descriptor
// validation aborts the process. An ASTC texture is created as RGBA8 (sRGB variants as RGBA8 sRGB) and tagged; data
// uploaded into it (replaceRegion, blit copyFromBuffer:...toTexture:) is decoded with the system's Apple Texture
// Encoder (libate, at_encoder_decompress_texels) at upload time. Sampling then works on the RGBA8 texture natively.
// A view with an ASTC format of the same block size is an RGBA8 view, tagged the same way. Reading back (getBytes, blit
// copyFromTexture:...toBuffer:) gives ASTC blocks laid out as the caller asked: libate encodes the texels again (4x4
// and 8x8 only; the blocks are a new encoding of the decoded image, not the bytes uploaded). A readback of another
// block size is refused and logged, the caller's memory left as it was: RGBA8 rows written into memory sized for
// blocks would overrun it. Every path in the driver's texture class goes through these: the short replaceRegion and
// getBytes forms send the long ones (MTLIGAccelTexture, 26B131).
// -pixelFormat answers the ASTC format the app asked for to callers outside the Metal stack (diag#0055: WeatherMaps
// uploads a KTX tile only when tile.pixelFormat equals the KTX's ASTC format, else drops it as pixelFormatMismatch), and
// RGBA8 to Metal, MetalOld, the GPU drivers and our own shims, which work on the RGBA8 texture.
// AGB_ASTC_REPORT_RGBA8=1 turns that off (every caller sees RGBA8, as before).
#import <Foundation/Foundation.h>
#import <Metal/Metal.h>
#import <objc/runtime.h>
#import <objc/message.h>
#import <os/lock.h>
#import <dlfcn.h>
#import <mach-o/dyld.h>
#import <mach-o/getsect.h>
#import <stdatomic.h>
#import <AppleTextureEncoder.h>

void agb_astc_install(Class device, Class heap, Class blit, void (*log)(const char *, ...));

static void (*astc_log)(const char *, ...);
static char astcKey, hookedKey;

@interface AGBAstc : NSObject { @public at_encoder_t enc; NSUInteger bw, bh; MTLPixelFormat outFormat; } @end
@implementation AGBAstc @end

// ASTC sRGB formats are 186..200, LDR 204..218 (LDR = sRGB + 18); libate decodes LDR blocks.
static int is_astc(MTLPixelFormat pf) { return (pf >= 186 && pf <= 200) || (pf >= 204 && pf <= 218); }
static AGBAstc *info_for(MTLPixelFormat pf) {
    static NSMutableDictionary<NSNumber *, AGBAstc *> *cache; static os_unfair_lock lock = OS_UNFAIR_LOCK_INIT;
    os_unfair_lock_lock(&lock);
    if (!cache) cache = [NSMutableDictionary new];
    AGBAstc *i = cache[@(pf)];
    if (!i) {
        int srgb = pf <= 200; MTLPixelFormat ldr = srgb ? pf + 18 : pf;
        for (int b = 0; b < 64 && !i; b++) {
            if (at_block_format_to_MTLPixelFormat((at_block_format_t)b) != ldr) continue;
            at_encoder_t e = at_encoder_create(at_texel_format_rgba8_unorm, at_alpha_not_premultiplied, (at_block_format_t)b,
                                               at_alpha_not_premultiplied, NULL);
            if (!e) break;
            i = [AGBAstc new]; i->enc = e;
            at_size_t d = at_encoder_get_block_dimensions(e); i->bw = d.x; i->bh = d.y;
            i->outFormat = srgb ? MTLPixelFormatRGBA8Unorm_sRGB : MTLPixelFormatRGBA8Unorm;
            cache[@(pf)] = i;
        }
        if (!i) astc_log("ASTC pixel format %lu: no decoder", (unsigned long)pf);
    }
    os_unfair_lock_unlock(&lock);
    return i;
}

// Decode `depth` slices of ASTC blocks into tightly packed RGBA8; returns malloc'd texels or NULL.
static uint8_t *decode(AGBAstc *i, const void *blocks, NSUInteger bpr, NSUInteger bpi, MTLSize size) {
    NSUInteger by = (size.height + i->bh - 1) / i->bh, outRow = size.width * 4, outImg = outRow * size.height;
    if (!bpi) bpi = bpr * by;
    uint8_t *out = malloc(outImg * MAX(size.depth, (NSUInteger)1));
    void *aligned = NULL;
    for (NSUInteger z = 0; z < MAX(size.depth, (NSUInteger)1); z++) {
        const uint8_t *src = (const uint8_t *)blocks + z * bpi;
        if ((uintptr_t)src & 15) {   // libate wants 16-byte aligned blocks
            if (!aligned && posix_memalign(&aligned, 16, bpr * by)) { free(out); return NULL; }
            memcpy(aligned, src, bpr * by); src = aligned;
        }
        at_block_buffer_t sb = { (void *)src, bpr, bpr * by };
        at_texel_region_t dr = { out + z * outImg, { (uint32_t)size.width, (uint32_t)size.height, 1 }, outRow, outImg };
        at_error_t err = at_encoder_decompress_texels(i->enc, &sb, &dr, at_flags_default);
        if (err != at_error_success) { astc_log("ASTC decode failed (%d)", (int)err); free(aligned); free(out); return NULL; }
    }
    free(aligned);
    return out;
}

// __TEXT ranges of the images that must see the texture as it is (RGBA8): Metal and MetalOld, MetalTools, the GPU
// drivers (Extensions), our Metal shims and this library. Filled as images load.
#define AGB_STACK_MAX 64
static struct { uintptr_t lo, hi; } stack_ranges[AGB_STACK_MAX];
static _Atomic int stack_count;
static void stack_image(const struct mach_header *mh, intptr_t slide) {
    Dl_info di; if (!dladdr(mh, &di) || !di.dli_fname) return;
    static const char *const marks[] = { "/Metal.framework/", "/MetalTools.framework/", "/Extensions/", "libmetal-framebuffer",
                                         "libmetalold-selectors", "libargbuf" };
    int hit = 0;
    for (size_t k = 0; k < sizeof marks / sizeof *marks && !hit; k++) hit = strstr(di.dli_fname, marks[k]) != NULL;
    Dl_info self; if (!hit && dladdr((const void *)stack_image, &self) && self.dli_fbase == (void *)mh) hit = 1;
    if (!hit) return;
    unsigned long size = 0; uint8_t *text = getsegmentdata((const struct mach_header_64 *)mh, "__TEXT", &size);
    if (!text || !size) return;
    int n = atomic_load(&stack_count); if (n >= AGB_STACK_MAX) return;
    stack_ranges[n].lo = (uintptr_t)text; stack_ranges[n].hi = (uintptr_t)text + size;
    atomic_store(&stack_count, n + 1);   // dyld calls this serially
}
static int from_stack(uintptr_t pc) {
    int n = atomic_load(&stack_count);
    for (int k = 0; k < n; k++) if (pc >= stack_ranges[k].lo && pc < stack_ranges[k].hi) return 1;
    return 0;
}
static char formatKey;   // the ASTC pixel format the app asked for, on the texture
NSUInteger agb_astc_app_format(id tex);   // that format, or 0 (trace.m)
NSUInteger agb_astc_app_format(id tex) { return tex ? [objc_getAssociatedObject(tex, &formatKey) unsignedIntegerValue] : 0; }

// The texture-class hooks go on the first time a class makes an ASTC texture. Each method is hooked once: a class that
// inherits an already hooked method (a second texture class, a subclass) keeps it, since a second hook would decode
// the blocks twice. Each hook keeps the IMP it replaced. Installed under a lock: VFX's render threads make their first
// ASTC textures at the same time. (Before 2026-12-13 the upload hook's original was one global that a second install
// pointed at the hook itself; Weather's next upload recursed until the stack ran out.)
static os_unfair_lock hook_lock = OS_UNFAIR_LOCK_INIT;
static IMP our_imps[16];
static int our_count;
static BOOL ours(IMP imp) { for (int k = 0; k < our_count; k++) if (our_imps[k] == imp) return YES; return NO; }
static void put_hook(Class c, Method m, SEL s, IMP imp) {
    if (our_count < (int)(sizeof our_imps / sizeof *our_imps)) our_imps[our_count++] = imp;
    // the method is usually inherited: add it to this class so the superclass (other texture classes) is untouched
    if (!class_addMethod(c, s, imp, method_getTypeEncoding(m))) method_setImplementation(m, imp);
}

typedef MTLPixelFormat (*FormatIMP)(id, SEL);
static void hook_pixel_format(Class c) {
    if (getenv("AGB_ASTC_REPORT_RGBA8")) return;
    static dispatch_once_t once; dispatch_once(&once, ^{ _dyld_register_func_for_add_image(stack_image); });
    SEL s = @selector(pixelFormat);
    Method m = class_getInstanceMethod(c, s); if (!m) { astc_log("%s lacks pixelFormat", class_getName(c)); return; }
    if (ours(method_getImplementation(m))) return;
    FormatIMP orig = (FormatIMP)method_getImplementation(m);
    put_hook(c, m, s, imp_implementationWithBlock(^MTLPixelFormat(id tex) {
        uintptr_t pc = (uintptr_t)__builtin_return_address(0);
        if (from_stack(pc)) return orig(tex, s);
        NSNumber *f = objc_getAssociatedObject(tex, &formatKey);
        return f ? (MTLPixelFormat)f.unsignedLongValue : orig(tex, s);
    }));
}

// libate encodes ASTC 4x4 and 8x8 (LDR) only (AppleTextureEncoder.h, at_encoder_compress_texels)
static BOOL can_encode(AGBAstc *i) { return (i->bw == 4 && i->bh == 4) || (i->bw == 8 && i->bh == 8); }

// Encode `depth` slices of tightly packed RGBA8 texels of `size` into ASTC blocks at dst, with the caller's bytes per
// row and per image (0: packed). Writes nothing on failure.
static BOOL encode(AGBAstc *i, const uint8_t *texels, MTLSize size, uint8_t *dst, NSUInteger bpr, NSUInteger bpi) {
    NSUInteger bx = (size.width + i->bw - 1) / i->bw, by = (size.height + i->bh - 1) / i->bh, row = bx * 16, img = row * by;
    NSUInteger depth = MAX(size.depth, (NSUInteger)1), inRow = size.width * 4, inImg = inRow * size.height;
    if (!bpr) bpr = row;
    if (!bpi) bpi = bpr * by;
    if (!can_encode(i) || bpr < row || !size.width || !size.height) return NO;
    uint8_t *blocks = NULL;   // libate wants 16-byte aligned blocks; the caller's rows may also be padded
    if (posix_memalign((void **)&blocks, 16, img * depth)) return NO;
    for (NSUInteger z = 0; z < depth; z++) {
        at_texel_region_t src = { (void *)(texels + z * inImg), { (uint32_t)size.width, (uint32_t)size.height, 1 }, inRow, inImg };
        at_block_buffer_t out = { blocks + z * img, row, img };
        float err = at_encoder_compress_texels(i->enc, &src, &out, 1.0f / 1024, at_flags_default);
        if (err < 0) { astc_log("ASTC encode failed (%d)", (int)err); free(blocks); return NO; }
    }
    for (NSUInteger z = 0; z < depth; z++)
        for (NSUInteger y = 0; y < by; y++) memcpy(dst + z * bpi + y * bpr, blocks + z * img + y * row, row);
    free(blocks);
    return YES;
}

typedef void (*GetBytesIMP)(id, SEL, void *, NSUInteger, NSUInteger, MTLRegion, NSUInteger, NSUInteger);
static void hook_get_bytes(Class c) {
    SEL s = @selector(getBytes:bytesPerRow:bytesPerImage:fromRegion:mipmapLevel:slice:);
    Method m = class_getInstanceMethod(c, s); if (!m) { astc_log("%s lacks getBytes", class_getName(c)); return; }
    if (ours(method_getImplementation(m))) return;
    GetBytesIMP orig = (GetBytesIMP)method_getImplementation(m);
    put_hook(c, m, s, imp_implementationWithBlock(^(id tex, void *bytes, NSUInteger bpr, NSUInteger bpi, MTLRegion r, NSUInteger level,
                                                    NSUInteger slice) {
        AGBAstc *i = objc_getAssociatedObject(tex, &astcKey);
        if (!i || !bytes) { orig(tex, s, bytes, bpr, bpi, r, level, slice); return; }
        if (!can_encode(i)) {
            astc_log("getBytes of ASTC %lux%lu: libate cannot encode this block size; the caller's memory is left as it was",
                     (unsigned long)i->bw, (unsigned long)i->bh);
            return;
        }
        NSUInteger row = r.size.width * 4, img = row * r.size.height;
        uint8_t *t = malloc(img * MAX(r.size.depth, (NSUInteger)1)); if (!t) return;
        orig(tex, s, t, row, img, r, level, slice);
        if (!encode(i, t, r.size, bytes, bpr, bpi)) astc_log("getBytes of ASTC %lux%lu: not encoded", (unsigned long)i->bw, (unsigned long)i->bh);
        free(t);
    }));
}

// A view with an ASTC format of an ASTC texture: the same view in RGBA8 (sRGB as the format asks), tagged with the
// format. Another block size is not a view Metal allows: nil, logged.
static id astc_view(id tex, MTLPixelFormat pf, id (^make)(MTLPixelFormat)) {
    AGBAstc *i = objc_getAssociatedObject(tex, &astcKey), *vi = i && is_astc(pf) ? info_for(pf) : nil;
    if (!vi) return make(pf);
    if (vi->bw != i->bw || vi->bh != i->bh) {
        astc_log("view of an ASTC %lux%lu texture as format %lu: block sizes differ", (unsigned long)i->bw, (unsigned long)i->bh, (unsigned long)pf);
        return nil;
    }
    id v = make(vi->outFormat);
    if (v) {
        objc_setAssociatedObject(v, &astcKey, vi, OBJC_ASSOCIATION_RETAIN_NONATOMIC);
        objc_setAssociatedObject(v, &formatKey, @(pf), OBJC_ASSOCIATION_RETAIN_NONATOMIC);
    }
    return v;
}
typedef id (*ViewIMP)(id, SEL, MTLPixelFormat) __attribute__((ns_returns_retained));
typedef id (*ViewRangeIMP)(id, SEL, MTLPixelFormat, MTLTextureType, NSRange, NSRange) __attribute__((ns_returns_retained));
typedef id (*ViewSwizzleIMP)(id, SEL, MTLPixelFormat, MTLTextureType, NSRange, NSRange, MTLTextureSwizzleChannels) __attribute__((ns_returns_retained));
static void hook_views(Class c) {
    SEL s1 = @selector(newTextureViewWithPixelFormat:), s2 = @selector(newTextureViewWithPixelFormat:textureType:levels:slices:),
        s3 = @selector(newTextureViewWithPixelFormat:textureType:levels:slices:swizzle:);
    Method m1 = class_getInstanceMethod(c, s1), m2 = class_getInstanceMethod(c, s2), m3 = class_getInstanceMethod(c, s3);
    if (m1 && !ours(method_getImplementation(m1))) {
        ViewIMP o = (ViewIMP)method_getImplementation(m1);
        put_hook(c, m1, s1, imp_implementationWithBlock(^id(id tex, MTLPixelFormat pf) __attribute__((ns_returns_retained)) {
            return astc_view(tex, pf, ^id(MTLPixelFormat f) { return o(tex, s1, f); });
        }));
    }
    if (m2 && !ours(method_getImplementation(m2))) {
        ViewRangeIMP o = (ViewRangeIMP)method_getImplementation(m2);
        put_hook(c, m2, s2, imp_implementationWithBlock(^id(id tex, MTLPixelFormat pf, MTLTextureType type, NSRange levels, NSRange slices)
                                                         __attribute__((ns_returns_retained)) {
            return astc_view(tex, pf, ^id(MTLPixelFormat f) { return o(tex, s2, f, type, levels, slices); });
        }));
    }
    if (m3 && !ours(method_getImplementation(m3))) {
        ViewSwizzleIMP o = (ViewSwizzleIMP)method_getImplementation(m3);
        put_hook(c, m3, s3, imp_implementationWithBlock(^id(id tex, MTLPixelFormat pf, MTLTextureType type, NSRange levels, NSRange slices,
                                                            MTLTextureSwizzleChannels sw) __attribute__((ns_returns_retained)) {
            return astc_view(tex, pf, ^id(MTLPixelFormat f) { return o(tex, s3, f, type, levels, slices, sw); });
        }));
    }
}

typedef void (*ReplaceIMP)(id, SEL, MTLRegion, NSUInteger, NSUInteger, const void *, NSUInteger, NSUInteger);
static void hook_replace(Class c) {
    SEL s = @selector(replaceRegion:mipmapLevel:slice:withBytes:bytesPerRow:bytesPerImage:);
    Method m = class_getInstanceMethod(c, s); if (!m) { astc_log("%s lacks replaceRegion", class_getName(c)); return; }
    if (ours(method_getImplementation(m))) return;
    ReplaceIMP orig = (ReplaceIMP)method_getImplementation(m);
    put_hook(c, m, s, imp_implementationWithBlock(^(id tex, MTLRegion r, NSUInteger level, NSUInteger slice, const void *bytes,
                                                    NSUInteger bpr, NSUInteger bpi) {
        AGBAstc *i = objc_getAssociatedObject(tex, &astcKey);
        if (!i || !bytes) { orig(tex, s, r, level, slice, bytes, bpr, bpi); return; }
        uint8_t *t = decode(i, bytes, bpr, bpi, r.size);
        if (!t) return;
        orig(tex, s, r, level, slice, t, r.size.width * 4, r.size.width * 4 * r.size.height);
        free(t);
    }));
}

static void hook_texture_class(Class c) {
    os_unfair_lock_lock(&hook_lock);
    if (!objc_getAssociatedObject(c, &hookedKey)) {
        objc_setAssociatedObject(c, &hookedKey, @YES, OBJC_ASSOCIATION_RETAIN_NONATOMIC);
        hook_pixel_format(c);
        hook_replace(c);
        hook_get_bytes(c);
        hook_views(c);
    }
    os_unfair_lock_unlock(&hook_lock);
}

typedef id (*NewTexIMP)(id, SEL, MTLTextureDescriptor *) __attribute__((ns_returns_retained));
static void hook_new_texture(Class c) {
    SEL s = @selector(newTextureWithDescriptor:);
    Method m = class_getInstanceMethod(c, s); if (!m) return;
    __block NewTexIMP orig = (NewTexIMP)method_getImplementation(m);
    IMP imp = imp_implementationWithBlock(^id(id owner, MTLTextureDescriptor *td) __attribute__((ns_returns_retained)) {
        AGBAstc *i = td && is_astc(td.pixelFormat) ? info_for(td.pixelFormat) : nil;
        if (!i) return orig(owner, s, td);
        MTLTextureDescriptor *c2 = [td copy]; c2.pixelFormat = i->outFormat;
        id t = orig(owner, s, c2);
        if (t) {
            objc_setAssociatedObject(t, &astcKey, i, OBJC_ASSOCIATION_RETAIN_NONATOMIC);
            objc_setAssociatedObject(t, &formatKey, @(td.pixelFormat), OBJC_ASSOCIATION_RETAIN_NONATOMIC);
            hook_texture_class(object_getClass(t));
        }
        return t;
    });
    if (!class_addMethod(c, s, imp, method_getTypeEncoding(m))) method_setImplementation(class_getInstanceMethod(c, s), imp);
}

typedef void (*BlitIMP)(id, SEL, id, NSUInteger, NSUInteger, NSUInteger, MTLSize, id, NSUInteger, NSUInteger, MTLOrigin);
typedef void (*BlitOptIMP)(id, SEL, id, NSUInteger, NSUInteger, NSUInteger, MTLSize, id, NSUInteger, NSUInteger, MTLOrigin, MTLBlitOption);
static char tempsKey;
// The decoded copy lives in a new shared buffer kept alive with the encoder.
static id<MTLBuffer> decoded_buffer(id enc, id<MTLBuffer> src, NSUInteger off, NSUInteger bpr, NSUInteger bpi, MTLSize size, AGBAstc *i) {
    const uint8_t *p = src.contents;
    if (!p) { astc_log("ASTC blit from a buffer without CPU contents"); return nil; }
    uint8_t *t = decode(i, p + off, bpr, bpi, size); if (!t) return nil;
    NSUInteger len = size.width * 4 * size.height * MAX(size.depth, (NSUInteger)1);
    id<MTLBuffer> b = [src.device newBufferWithBytes:t length:len options:MTLResourceStorageModeShared];
    free(t);
    NSMutableArray *temps = objc_getAssociatedObject(enc, &tempsKey);
    if (!temps) { temps = [NSMutableArray new]; objc_setAssociatedObject(enc, &tempsKey, temps, OBJC_ASSOCIATION_RETAIN_NONATOMIC); }
    if (b) [temps addObject:b];
    return b;
}
// Blit readback (copyFromTexture:...toBuffer:) of an ASTC texture: the GPU copies the RGBA8 texels into a buffer of
// ours, and the command buffer's completed handler encodes them into the caller's buffer, before the handlers added
// after this copy and before waitUntilCompleted returns. Refused (logged, nothing copied) when libate cannot encode the
// block size, the destination has no CPU contents (private storage), or the encoder gives no command buffer.
static void readback(id enc, id<MTLTexture> tex, MTLSize size, id<MTLBuffer> dst, NSUInteger off, NSUInteger bpr, NSUInteger bpi,
                     AGBAstc *i, void (^copy)(id<MTLBuffer> tmp, NSUInteger row, NSUInteger img)) {
    uint8_t *p = dst.contents;
    SEL getcb = sel_registerName("commandBuffer");   // MetalOld's -[_MTLCommandEncoder commandBuffer]
    id<MTLCommandBuffer> cb = [enc respondsToSelector:getcb] ? ((id (*)(id, SEL))objc_msgSend)(enc, getcb) : nil;
    if (!can_encode(i) || !p || !cb) {
        astc_log("blit readback of ASTC %lux%lu refused (%s)", (unsigned long)i->bw, (unsigned long)i->bh,
                 !can_encode(i) ? "libate cannot encode this block size" : !p ? "destination without CPU contents" : "no command buffer");
        return;
    }
    NSUInteger depth = MAX(size.depth, (NSUInteger)1), row = size.width * 4, img = row * size.height;
    id<MTLBuffer> tmp = [tex.device newBufferWithLength:img * depth options:MTLResourceStorageModeShared];
    if (!tmp) return;
    copy(tmp, row, img);
    [cb addCompletedHandler:^(id<MTLCommandBuffer> b) {
        if (b.status == MTLCommandBufferStatusCompleted && !encode(i, tmp.contents, size, p + off, bpr, bpi))
            astc_log("blit readback of ASTC %lux%lu: not encoded", (unsigned long)i->bw, (unsigned long)i->bh);
        (void)dst;   // keeps the destination alive until the blocks are in it
    }];
}
typedef void (*ToBufferIMP)(id, SEL, id, NSUInteger, NSUInteger, MTLOrigin, MTLSize, id, NSUInteger, NSUInteger, NSUInteger);
typedef void (*ToBufferOptIMP)(id, SEL, id, NSUInteger, NSUInteger, MTLOrigin, MTLSize, id, NSUInteger, NSUInteger, NSUInteger, MTLBlitOption);
static void hook_blit_readback(Class c) {
    SEL s1 = @selector(copyFromTexture:sourceSlice:sourceLevel:sourceOrigin:sourceSize:toBuffer:destinationOffset:destinationBytesPerRow:destinationBytesPerImage:);
    SEL s2 = @selector(copyFromTexture:sourceSlice:sourceLevel:sourceOrigin:sourceSize:toBuffer:destinationOffset:destinationBytesPerRow:destinationBytesPerImage:options:);
    Method m1 = class_getInstanceMethod(c, s1), m2 = class_getInstanceMethod(c, s2);
    if (m1) {
        __block ToBufferIMP o1 = (ToBufferIMP)method_getImplementation(m1);
        method_setImplementation(m1, imp_implementationWithBlock(^(id enc, id<MTLTexture> tex, NSUInteger slice, NSUInteger level, MTLOrigin o,
                                                                  MTLSize size, id<MTLBuffer> buf, NSUInteger off, NSUInteger bpr, NSUInteger bpi) {
            AGBAstc *i = tex ? objc_getAssociatedObject(tex, &astcKey) : nil;
            if (!i) { o1(enc, s1, tex, slice, level, o, size, buf, off, bpr, bpi); return; }
            readback(enc, tex, size, buf, off, bpr, bpi, i, ^(id<MTLBuffer> tmp, NSUInteger row, NSUInteger img) {
                o1(enc, s1, tex, slice, level, o, size, tmp, 0, row, img); });
        }));
    }
    if (m2) {
        __block ToBufferOptIMP o2 = (ToBufferOptIMP)method_getImplementation(m2);
        method_setImplementation(m2, imp_implementationWithBlock(^(id enc, id<MTLTexture> tex, NSUInteger slice, NSUInteger level, MTLOrigin o,
                                                                  MTLSize size, id<MTLBuffer> buf, NSUInteger off, NSUInteger bpr, NSUInteger bpi,
                                                                  MTLBlitOption opt) {
            AGBAstc *i = tex ? objc_getAssociatedObject(tex, &astcKey) : nil;
            if (!i) { o2(enc, s2, tex, slice, level, o, size, buf, off, bpr, bpi, opt); return; }
            readback(enc, tex, size, buf, off, bpr, bpi, i, ^(id<MTLBuffer> tmp, NSUInteger row, NSUInteger img) {
                o2(enc, s2, tex, slice, level, o, size, tmp, 0, row, img, opt); });
        }));
    }
}

static void hook_blit(Class c) {
    SEL s1 = @selector(copyFromBuffer:sourceOffset:sourceBytesPerRow:sourceBytesPerImage:sourceSize:toTexture:destinationSlice:destinationLevel:destinationOrigin:);
    SEL s2 = @selector(copyFromBuffer:sourceOffset:sourceBytesPerRow:sourceBytesPerImage:sourceSize:toTexture:destinationSlice:destinationLevel:destinationOrigin:options:);
    Method m1 = class_getInstanceMethod(c, s1), m2 = class_getInstanceMethod(c, s2);
    if (m1) {
        __block BlitIMP o1 = (BlitIMP)method_getImplementation(m1);
        method_setImplementation(m1, imp_implementationWithBlock(^(id enc, id<MTLBuffer> buf, NSUInteger off, NSUInteger bpr, NSUInteger bpi, MTLSize size,
                                                                  id<MTLTexture> tex, NSUInteger slice, NSUInteger level, MTLOrigin o) {
            AGBAstc *i = tex ? objc_getAssociatedObject(tex, &astcKey) : nil;
            id<MTLBuffer> d = i ? decoded_buffer(enc, buf, off, bpr, bpi, size, i) : nil;
            if (d) o1(enc, s1, d, 0, size.width * 4, size.width * 4 * size.height, size, tex, slice, level, o);
            else if (!i) o1(enc, s1, buf, off, bpr, bpi, size, tex, slice, level, o);
        }));
    }
    if (m2) {
        __block BlitOptIMP o2 = (BlitOptIMP)method_getImplementation(m2);
        method_setImplementation(m2, imp_implementationWithBlock(^(id enc, id<MTLBuffer> buf, NSUInteger off, NSUInteger bpr, NSUInteger bpi, MTLSize size,
                                                                  id<MTLTexture> tex, NSUInteger slice, NSUInteger level, MTLOrigin o, MTLBlitOption opt) {
            AGBAstc *i = tex ? objc_getAssociatedObject(tex, &astcKey) : nil;
            id<MTLBuffer> d = i ? decoded_buffer(enc, buf, off, bpr, bpi, size, i) : nil;
            if (d) o2(enc, s2, d, 0, size.width * 4, size.width * 4 * size.height, size, tex, slice, level, o, opt);
            else if (!i) o2(enc, s2, buf, off, bpr, bpi, size, tex, slice, level, o, opt);
        }));
    }
}

// With the hooks above the device supports ASTC textures, so it says so. MetalOld answers isASTCPixelFormatsSupported
// NO for the HD 4000 (no ASTC sampler), and frameworks that check it refuse ASTC images before creating a texture: VFX
// logs "Compression type %d not supported" for each, so Weather's sky draws none of its 263 ASTC 4x4/6x6 cloud
// textures. The answer is YES only when libate can decode, and only on the device class given (the HD 4000 driver's);
// AGB_ASTC_KEEP_UNSUPPORTED=1 keeps MetalOld's NO.
static void claim_astc(Class device) {
    if (getenv("AGB_ASTC_KEEP_UNSUPPORTED")) return;
    if (!info_for(MTLPixelFormatASTC_4x4_LDR)) { astc_log("ASTC: no decoder; isASTCPixelFormatsSupported stays NO"); return; }
    SEL s = sel_registerName("isASTCPixelFormatsSupported");   // SPI: not in the SDK headers
    Method m = class_getInstanceMethod(device, s);
    IMP yes = imp_implementationWithBlock(^BOOL(id d) { (void)d; return YES; });
    // usually inherited (_MTLDevice): add it to this class so other device classes keep their own answer
    if (!class_addMethod(device, s, yes, m ? method_getTypeEncoding(m) : "c16@0:8")) method_setImplementation(m, yes);
}

void agb_astc_install(Class device, Class heap, Class blit, void (*log)(const char *, ...)) {
    astc_log = log;
    if (getenv("AGB_ASTC_DISABLE")) return;
    hook_new_texture(device);
    if (heap) hook_new_texture(heap);
    if (blit) { hook_blit(blit); hook_blit_readback(blit); }
    claim_astc(device);
}
