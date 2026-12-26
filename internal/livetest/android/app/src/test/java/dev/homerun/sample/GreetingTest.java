package dev.homerun.sample;

import static org.junit.Assert.assertEquals;

import org.junit.Test;

public class GreetingTest {
    @Test
    public void greets() {
        assertEquals("Hello from homerun", Greeting.of("homerun"));
    }
}
