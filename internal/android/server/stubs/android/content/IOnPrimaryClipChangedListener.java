package android.content;

// Compile-time stand-in for the hidden framework interface. It is left out of
// the dex so the phone's own class is used at runtime.
public interface IOnPrimaryClipChangedListener extends android.os.IInterface {
    void dispatchPrimaryClipChanged() throws android.os.RemoteException;

    abstract class Stub extends android.os.Binder implements IOnPrimaryClipChangedListener {
        public Stub() {
            throw new RuntimeException("stub");
        }

        @Override
        public android.os.IBinder asBinder() {
            throw new RuntimeException("stub");
        }
    }
}
