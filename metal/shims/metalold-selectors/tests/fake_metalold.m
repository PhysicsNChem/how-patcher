// fake_metalold: stand-ins for MetalOld's command buffer classes, built by tests/test_shim.py as a dylib named
// MetalOld.dylib in the folder that holds the fake wrapper (named Metal), as Metal.framework/Versions/A holds both on
// the image: the shim replaces a method only when its code lies in that wrapper.
#import "fake_metalold.h"

@implementation Fake_MTLCommandBuffer { NSCondition *_cond; BOOL _scheduledDone, _completedDone; }
- (instancetype)init { if ((self = [super init])) _cond = [NSCondition new]; return self; }
- (void)encodeSignalEvent:(id)event value:(uint64_t)value { (void)event; self.signalled = value; }
- (void)waitUntilScheduled { [_cond lock]; while (!_scheduledDone) [_cond wait]; [_cond unlock]; }
- (void)waitUntilCompleted { [_cond lock]; while (!_completedDone) [_cond wait]; [_cond unlock]; }
- (void)schedule { [_cond lock]; _scheduledDone = YES; [_cond broadcast]; [_cond unlock]; }
- (void)complete { [_cond lock]; _scheduledDone = _completedDone = YES; [_cond broadcast]; [_cond unlock]; }
@end

@implementation Ext_MTLCommandBuffer @end
