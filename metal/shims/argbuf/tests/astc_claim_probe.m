// Host model of the ASTC capability answer: MetalOld's _MTLDevice answers isASTCPixelFormatsSupported NO for the
// HD 4000, and VFX refuses every ASTC image when it does (Weather's sky: "Compression type %d not supported", no
// clouds). agb_astc_install on the driver's device class (here FakeIGDevice, which inherits the answer from
// FakeBaseDevice as MTLIGAccelDevice inherits it from _MTLDevice) makes that class answer YES once libate can decode;
// the base class, standing for every other device class, keeps NO.
// Prints "base N driver N" (answers after the install).
#import <Foundation/Foundation.h>
#import <objc/message.h>
#include <stdarg.h>
void agb_astc_install(Class device, Class heap, Class blit, void (*log)(const char *, ...));
static void log_line(const char *f, ...) {
    va_list a; va_start(a, f); fprintf(stderr, "astc: "); vfprintf(stderr, f, a); fputc('\n', stderr); va_end(a);
}

@interface FakeBaseDevice : NSObject @end
@implementation FakeBaseDevice
- (BOOL)isASTCPixelFormatsSupported { return NO; }
- (id)newTextureWithDescriptor:(id)descriptor { (void)descriptor; return nil; }
@end
@interface FakeIGDevice : FakeBaseDevice @end
@implementation FakeIGDevice @end

static int answer(id d) { return ((BOOL (*)(id, SEL))objc_msgSend)(d, sel_registerName("isASTCPixelFormatsSupported")); }

int main(void) { @autoreleasepool {
    agb_astc_install(FakeIGDevice.class, nil, nil, log_line);
    printf("base %d driver %d\n", answer([FakeBaseDevice new]), answer([FakeIGDevice new]));
    return 0;
} }
