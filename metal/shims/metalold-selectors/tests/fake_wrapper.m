// fake_wrapper: stands in for OCLP's Metal wrapper, which adds empty methods to MetalOld's classes from its own image
// (category "Stub"). Built as its own dylib by tests/test_shim.py, so the stubs' code lies outside the image of the
// class they are added to, as on the image.
// usage: dlopen it, then fake_wrapper_install(CLASS_NAME) -> number of stubs added (2).
#import <Foundation/Foundation.h>
#import <objc/runtime.h>

// the wrapper's -[_MTLCommandBuffer(Stub) __waitUntilCompletedAsync:] and __waitUntilScheduledAsync:: no code at all
static void empty_stub(id self, SEL _cmd, id block) { (void)self; (void)_cmd; (void)block; }

__attribute__((visibility("default"))) int fake_wrapper_install(const char *name) {
    Class cls = objc_getClass(name);
    if (!cls) return 0;
    int added = 0;
    added += class_addMethod(cls, sel_registerName("__waitUntilCompletedAsync:"), (IMP)empty_stub, "v24@0:8@16");
    added += class_addMethod(cls, sel_registerName("__waitUntilScheduledAsync:"), (IMP)empty_stub, "v24@0:8@16");
    return added;
}
