package dev.homerun.sample;

final class Greeting {
    private Greeting() {}

    static String of(String name) {
        return "Hello from " + name;
    }
}
